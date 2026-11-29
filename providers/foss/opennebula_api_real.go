package foss

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// OpenNebula error codes returned as the third element of every response.
const (
	oneErrAuthentication = 0x0100
	oneErrAuthorization  = 0x0200
	oneErrNoExists       = 0x0400
	oneErrAction         = 0x0800
)

// oneError is a failed OpenNebula call.
type oneError struct {
	Method  string
	Code    int
	Message string
}

func (e *oneError) Error() string {
	hint := ""
	switch e.Code {
	case oneErrAuthentication:
		hint = " (check username and password in the habitat block)"
	case oneErrAuthorization:
		hint = " (this user is not allowed to do that)"
	case oneErrAction:
		hint = " (the resource is in the wrong state for this)"
	}
	return fmt.Sprintf("opennebula: %s: %s%s", e.Method, e.Message, hint)
}

func oneNotFound(err error) bool {
	var oe *oneError
	return errors.As(err, &oe) && oe.Code == oneErrNoExists
}

// realOpenNebulaAPI implements opennebulaAPI with the OpenNebula XML-RPC
// API. Every call carries the session string "username:password" and
// returns [success, value-or-error-message, error-code, ...].
type realOpenNebulaAPI struct {
	client   *http.Client
	endpoint string
	session  string
	attempts int                                              // total tries for a retryable failure
	sleep    func(ctx context.Context, d time.Duration) error // replaced in tests
}

func newRealOpenNebulaAPI(client *http.Client, endpoint, username, password string) *realOpenNebulaAPI {
	return &realOpenNebulaAPI{
		client: client, endpoint: endpoint, session: username + ":" + password,
		attempts: defaultAPIAttempts, sleep: sleepContext,
	}
}

// oneRepeatable reports whether a method can be sent again when it is
// unknown whether the first attempt took effect. Creating something cannot:
// a repeat could create a second VM or network.
func oneRepeatable(method string) bool {
	return !strings.HasSuffix(method, ".allocate") && !strings.HasSuffix(method, ".instantiate")
}

// call runs one method and returns its value.
func (r *realOpenNebulaAPI) call(ctx context.Context, method string, params ...interface{}) (interface{}, error) {
	all := append([]interface{}{r.session}, params...)
	var (
		result []interface{}
		err    error
	)
	for attempt := 0; ; attempt++ {
		result, err = xmlrpcCall(ctx, r.client, r.endpoint, method, all...)
		if err == nil || ctx.Err() != nil || attempt+1 >= r.attempts {
			break
		}
		// A rate-limiting proxy did not pass the call on, so any method may
		// be repeated. Otherwise only repeatable methods are.
		var he *xmlrpcHTTPError
		rateLimited := errors.As(err, &he) && he.Status == http.StatusTooManyRequests
		transient := !errors.As(err, &he) || he.Status == http.StatusBadGateway ||
			he.Status == http.StatusServiceUnavailable || he.Status == http.StatusGatewayTimeout
		if !rateLimited && !(transient && oneRepeatable(method)) {
			break
		}
		retryAfter := ""
		if he != nil {
			retryAfter = he.RetryAfter
		}
		if serr := r.sleep(ctx, retryDelay(attempt, retryAfter)); serr != nil {
			return nil, serr
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Transport errors are reported without the session string.
		return nil, fmt.Errorf("opennebula: %s at %s: %w", method, r.endpoint, err)
	}
	if len(result) < 2 {
		return nil, fmt.Errorf("opennebula: %s returned an unexpected response", method)
	}
	ok, _ := result[0].(bool)
	if !ok {
		oe := &oneError{Method: method, Message: fmt.Sprint(result[1])}
		if len(result) > 2 {
			oe.Code, _ = result[2].(int)
		}
		return nil, oe
	}
	return result[1], nil
}

func (r *realOpenNebulaAPI) callID(ctx context.Context, method string, params ...interface{}) (int, error) {
	value, err := r.call(ctx, method, params...)
	if err != nil {
		return 0, err
	}
	id, ok := value.(int)
	if !ok {
		return 0, fmt.Errorf("opennebula: %s did not return an ID", method)
	}
	return id, nil
}

// info fetches an object's XML into out. A missing object returns false.
func (r *realOpenNebulaAPI) info(ctx context.Context, out interface{}, method string, params ...interface{}) (bool, error) {
	value, err := r.call(ctx, method, params...)
	if err != nil {
		if oneNotFound(err) {
			return false, nil
		}
		return false, err
	}
	doc, _ := value.(string)
	if err := xml.Unmarshal([]byte(doc), out); err != nil {
		return false, fmt.Errorf("opennebula: %s returned XML that cannot be read: %w", method, err)
	}
	return true, nil
}

// ── VM ────────────────────────────────────────────────────────────────────────

// OpenNebula VM states (STATE) and the one LCM state Gecko distinguishes.
var oneVMStates = map[int]string{
	0: "init", 1: "pending", 2: "hold", 3: "active", 4: "stopped", 5: "suspended",
	6: "done", 8: "poweroff", 9: "undeployed", 10: "cloning", 11: "cloning_failure",
}

const (
	oneVMStateActive = 3
	oneVMStateDone   = 6
	oneLCMRunning    = 3
)

type oneVMXML struct {
	ID       int    `xml:"ID"`
	Name     string `xml:"NAME"`
	State    int    `xml:"STATE"`
	LCMState int    `xml:"LCM_STATE"`
	Template struct {
		CPU    string `xml:"CPU"`
		Memory string `xml:"MEMORY"`
		NICs   []struct {
			IP string `xml:"IP"`
		} `xml:"NIC"`
	} `xml:"TEMPLATE"`
}

func (r *realOpenNebulaAPI) CreateVM(ctx context.Context, spec OneVMSpec) (int, error) {
	if spec.TemplateID >= 0 {
		// Instantiate a registered template; the extra template overrides it.
		return r.callID(ctx, "one.template.instantiate", spec.TemplateID, spec.Name, false, spec.Template, false)
	}
	if strings.TrimSpace(spec.Template) == "" {
		return 0, errors.New("opennebula: a VM needs template_id, or cpu and memory, or a raw template")
	}
	return r.callID(ctx, "one.vm.allocate", spec.Template, false)
}

func (r *realOpenNebulaAPI) GetVM(ctx context.Context, id int) (*OneVMInfo, error) {
	var vm oneVMXML
	found, err := r.info(ctx, &vm, "one.vm.info", id, false)
	if err != nil || !found {
		return nil, err
	}
	// A terminated VM stays in the database in state DONE.
	if vm.State == oneVMStateDone {
		return nil, nil
	}
	status := oneVMStates[vm.State]
	if status == "" {
		status = fmt.Sprintf("state-%d", vm.State)
	}
	if vm.State == oneVMStateActive && vm.LCMState == oneLCMRunning {
		status = "running"
	}
	info := &OneVMInfo{ID: vm.ID, Name: vm.Name, Status: status}
	// CPU is a share and may be fractional ("0.5"); Gecko reports whole CPUs.
	var cpu float64
	if _, err := fmt.Sscanf(vm.Template.CPU, "%g", &cpu); err == nil {
		info.CPU = int(cpu)
	}
	_, _ = fmt.Sscanf(vm.Template.Memory, "%d", &info.Memory)
	if len(vm.Template.NICs) > 0 {
		info.IP = vm.Template.NICs[0].IP
	}
	return info, nil
}

func (r *realOpenNebulaAPI) UpdateVM(ctx context.Context, id int, change OneVMChange) error {
	if change.Name != "" {
		if _, err := r.call(ctx, "one.vm.rename", id, change.Name); err != nil {
			return err
		}
	}
	if change.Capacity != "" {
		// enforce=true: do not overcommit the host to satisfy the resize.
		if _, err := r.call(ctx, "one.vm.resize", id, change.Capacity, true); err != nil {
			var oe *oneError
			if errors.As(err, &oe) && oe.Code == oneErrAction {
				return fmt.Errorf("%w. OpenNebula resizes a VM only while it is powered off or undeployed", err)
			}
			return err
		}
	}
	if change.UserTemplate != "" {
		// 1 = merge with the existing user template instead of replacing it.
		if _, err := r.call(ctx, "one.vm.update", id, change.UserTemplate, 1); err != nil {
			return err
		}
	}
	return nil
}

func (r *realOpenNebulaAPI) DeleteVM(ctx context.Context, id int) error {
	_, err := r.call(ctx, "one.vm.action", "terminate-hard", id)
	if oneNotFound(err) {
		return nil
	}
	return err
}

// ── Virtual network ───────────────────────────────────────────────────────────

func (r *realOpenNebulaAPI) CreateVNet(ctx context.Context, template string) (int, error) {
	// -1 places the network in the default cluster.
	return r.callID(ctx, "one.vn.allocate", template, -1)
}

func (r *realOpenNebulaAPI) GetVNet(ctx context.Context, id int) (*OneVNetInfo, error) {
	var vn struct {
		ID     int    `xml:"ID"`
		Name   string `xml:"NAME"`
		Bridge string `xml:"BRIDGE"`
	}
	found, err := r.info(ctx, &vn, "one.vn.info", id, false)
	if err != nil || !found {
		return nil, err
	}
	return &OneVNetInfo{ID: vn.ID, Name: vn.Name, Bridge: vn.Bridge}, nil
}

func (r *realOpenNebulaAPI) DeleteVNet(ctx context.Context, id int) error {
	_, err := r.call(ctx, "one.vn.delete", id)
	if oneNotFound(err) {
		return nil
	}
	return err
}

// ── Image ─────────────────────────────────────────────────────────────────────

var oneImageTypes = map[int]string{0: "OS", 1: "CDROM", 2: "DATABLOCK", 3: "KERNEL", 4: "RAMDISK", 5: "CONTEXT"}

func (r *realOpenNebulaAPI) CreateImage(ctx context.Context, template string, datastoreID int) (int, error) {
	// false: keep the datastore capacity check.
	return r.callID(ctx, "one.image.allocate", template, datastoreID, false)
}

func (r *realOpenNebulaAPI) GetImage(ctx context.Context, id int) (*OneImageInfo, error) {
	var img struct {
		ID   int    `xml:"ID"`
		Name string `xml:"NAME"`
		Type int    `xml:"TYPE"`
		Size int    `xml:"SIZE"`
	}
	found, err := r.info(ctx, &img, "one.image.info", id, false)
	if err != nil || !found {
		return nil, err
	}
	return &OneImageInfo{ID: img.ID, Name: img.Name, Type: oneImageTypes[img.Type], Size: img.Size}, nil
}

func (r *realOpenNebulaAPI) DeleteImage(ctx context.Context, id int) error {
	// false: do not force removal when the datastore operation fails.
	_, err := r.call(ctx, "one.image.delete", id, false)
	if oneNotFound(err) {
		return nil
	}
	return err
}

// ── VM template ───────────────────────────────────────────────────────────────

func (r *realOpenNebulaAPI) CreateTemplate(ctx context.Context, template string) (int, error) {
	return r.callID(ctx, "one.template.allocate", template)
}

func (r *realOpenNebulaAPI) GetTemplate(ctx context.Context, id int) (*OneTemplateInfo, error) {
	var tmpl struct {
		ID       int    `xml:"ID"`
		Name     string `xml:"NAME"`
		Template struct {
			Description string `xml:"DESCRIPTION"`
		} `xml:"TEMPLATE"`
	}
	found, err := r.info(ctx, &tmpl, "one.template.info", id, false, false)
	if err != nil || !found {
		return nil, err
	}
	return &OneTemplateInfo{ID: tmpl.ID, Name: tmpl.Name, Description: tmpl.Template.Description}, nil
}

func (r *realOpenNebulaAPI) DeleteTemplate(ctx context.Context, id int) error {
	// false: leave the images the template refers to.
	_, err := r.call(ctx, "one.template.delete", id, false)
	if oneNotFound(err) {
		return nil
	}
	return err
}
