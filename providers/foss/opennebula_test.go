package foss

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gecko-iac/gecko/internal/core"
)

// fakeOpenNebula imitates the OpenNebula XML-RPC endpoint: it parses real
// methodCall documents, checks the session string and the number and types
// of the parameters each method takes, and answers with the documented
// [success, value, error-code] array.
type fakeOpenNebula struct {
	mu      sync.Mutex
	nextID  int
	vms     map[int]map[string]string
	objects map[string]map[int]map[string]string // kind -> id -> attributes
	calls   []string
	// lastTemplate is the template text of the last allocate call.
	lastTemplate string
}

type rpcCall struct {
	Method string `xml:"methodName"`
	Params []struct {
		String  *string `xml:"value>string"`
		Int     *string `xml:"value>int"`
		Boolean *string `xml:"value>boolean"`
	} `xml:"params>param"`
}

func newFakeOpenNebula(t *testing.T) (*fakeOpenNebula, *httptest.Server) {
	f := &fakeOpenNebula{
		vms:     map[int]map[string]string{},
		objects: map[string]map[int]map[string]string{"vn": {}, "image": {}, "template": {}},
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

// templateAttrs parses ATTR="value" lines.
func templateAttrs(template string) map[string]string {
	attrs := map[string]string{}
	for _, line := range strings.Split(template, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		attrs[strings.TrimSpace(key)] = strings.Trim(strings.TrimSpace(value), `"`)
	}
	return attrs
}

func (f *fakeOpenNebula) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, _ := io.ReadAll(r.Body)
	var call rpcCall
	if err := xml.Unmarshal(raw, &call); err != nil || r.Header.Get("Content-Type") != "text/xml" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	f.calls = append(f.calls, call.Method)

	respond := func(ok bool, value interface{}, code int) {
		var v string
		switch x := value.(type) {
		case int:
			v = fmt.Sprintf("<i4>%d</i4>", x)
		default:
			var b strings.Builder
			_ = xml.EscapeText(&b, []byte(fmt.Sprint(x)))
			v = "<string>" + b.String() + "</string>"
		}
		okText := "0"
		if ok {
			okText = "1"
		}
		fmt.Fprintf(w, `<?xml version="1.0"?><methodResponse><params><param><value><array><data>`+
			`<value><boolean>%s</boolean></value><value>%s</value><value><i4>%d</i4></value>`+
			`</data></array></value></param></params></methodResponse>`, okText, v, code)
	}
	// kinds describes the parameter types after the session: s, i or b.
	signature := map[string]string{
		"one.vm.allocate": "sb", "one.vm.info": "ib", "one.vm.action": "si", "one.vm.rename": "is",
		"one.vm.resize": "isb", "one.vm.update": "isi", "one.template.instantiate": "isbsb",
		"one.vn.allocate": "si", "one.vn.info": "ib", "one.vn.delete": "i",
		"one.image.allocate": "sib", "one.image.info": "ib", "one.image.delete": "ib",
		"one.template.allocate": "s", "one.template.info": "ibb", "one.template.delete": "ib",
	}
	want, known := signature[call.Method]
	if !known {
		respond(false, "unknown method "+call.Method, 0x1000)
		return
	}
	if len(call.Params) == 0 || call.Params[0].String == nil || *call.Params[0].String != "oneadmin:pw" {
		respond(false, "[one.auth] User couldn't be authenticated, aborting call.", 0x0100)
		return
	}
	args := call.Params[1:]
	if len(args) != len(want) {
		respond(false, fmt.Sprintf("wrong number of parameters for %s: got %d, want %d", call.Method, len(args), len(want)), 0x1000)
		return
	}
	str := func(i int) string { return *args[i].String }
	num := func(i int) int { var n int; _, _ = fmt.Sscanf(*args[i].Int, "%d", &n); return n }
	for i, kind := range want {
		bad := (kind == 's' && args[i].String == nil) || (kind == 'i' && args[i].Int == nil) || (kind == 'b' && args[i].Boolean == nil)
		if bad {
			respond(false, fmt.Sprintf("parameter %d of %s has the wrong type", i+1, call.Method), 0x1000)
			return
		}
	}
	notFound := func(kind string, id int) {
		respond(false, fmt.Sprintf("[%s] Error getting %s [%d].", call.Method, kind, id), 0x0400)
	}

	parts := strings.Split(call.Method, ".")
	kind, action := parts[1], parts[2]

	switch {
	case call.Method == "one.vm.allocate" || call.Method == "one.template.instantiate":
		var attrs map[string]string
		if call.Method == "one.vm.allocate" {
			f.lastTemplate = str(0)
			attrs = templateAttrs(str(0))
		} else {
			tmpl, ok := f.objects["template"][num(0)]
			if !ok {
				notFound("virtual machine template", num(0))
				return
			}
			attrs = map[string]string{}
			for k, v := range tmpl {
				attrs[k] = v
			}
			for k, v := range templateAttrs(str(3)) {
				attrs[k] = v
			}
			attrs["NAME"] = str(1)
			f.lastTemplate = str(3)
		}
		if attrs["CPU"] == "" || attrs["MEMORY"] == "" {
			respond(false, "[one.vm.allocate] Error allocating a new virtual machine. CPU and MEMORY are required.", 0x4000)
			return
		}
		f.nextID++
		attrs["STATE"], attrs["LCM_STATE"] = "3", "3"
		f.vms[f.nextID] = attrs
		respond(true, f.nextID, 0)

	case kind == "vm":
		idAt := 0
		if action == "action" {
			idAt = 1 // one.vm.action takes the action name first
		}
		id := num(idAt)
		vm, ok := f.vms[id]
		if !ok {
			notFound("virtual machine", id)
			return
		}
		switch action {
		case "info":
			respond(true, fmt.Sprintf("<VM><ID>%d</ID><NAME>%s</NAME><STATE>%s</STATE><LCM_STATE>%s</LCM_STATE>"+
				"<TEMPLATE><CPU>%s</CPU><MEMORY>%s</MEMORY><NIC><IP>192.0.2.10</IP></NIC></TEMPLATE></VM>",
				id, vm["NAME"], vm["STATE"], vm["LCM_STATE"], vm["CPU"], vm["MEMORY"]), 0)
		case "action":
			if str(0) != "terminate-hard" {
				respond(false, "unexpected action "+str(0), 0x1000)
				return
			}
			vm["STATE"] = "6" // DONE: still in the database
			respond(true, id, 0)
		case "rename":
			vm["NAME"] = str(1)
			respond(true, id, 0)
		case "resize":
			if vm["STATE"] == "3" {
				respond(false, "[one.vm.resize] Resize action is not available for state ACTIVE", 0x0800)
				return
			}
			for k, v := range templateAttrs(str(1)) {
				vm[k] = v
			}
			respond(true, id, 0)
		case "update":
			for k, v := range templateAttrs(str(1)) {
				vm[k] = v
			}
			respond(true, id, 0)
		}

	case action == "allocate":
		f.lastTemplate = str(0)
		attrs := templateAttrs(str(0))
		if attrs["NAME"] == "" {
			respond(false, "NAME is required", 0x4000)
			return
		}
		if kind == "vn" && attrs["VN_MAD"] == "" {
			respond(false, "[one.vn.allocate] VN_MAD is mandatory", 0x4000)
			return
		}
		if kind == "image" {
			attrs["DATASTORE"] = fmt.Sprint(num(1))
		}
		f.nextID++
		f.objects[kind][f.nextID] = attrs
		respond(true, f.nextID, 0)

	default:
		id := num(0)
		obj, ok := f.objects[kind][id]
		if !ok {
			notFound(kind, id)
			return
		}
		switch action {
		case "info":
			switch kind {
			case "vn":
				respond(true, fmt.Sprintf("<VNET><ID>%d</ID><NAME>%s</NAME><BRIDGE>%s</BRIDGE></VNET>", id, obj["NAME"], obj["BRIDGE"]), 0)
			case "image":
				typeCode := map[string]int{"OS": 0, "CDROM": 1, "DATABLOCK": 2}[obj["TYPE"]]
				respond(true, fmt.Sprintf("<IMAGE><ID>%d</ID><NAME>%s</NAME><TYPE>%d</TYPE><SIZE>%s</SIZE></IMAGE>", id, obj["NAME"], typeCode, obj["SIZE"]), 0)
			case "template":
				respond(true, fmt.Sprintf("<VMTEMPLATE><ID>%d</ID><NAME>%s</NAME><TEMPLATE><DESCRIPTION>%s</DESCRIPTION></TEMPLATE></VMTEMPLATE>", id, obj["NAME"], obj["DESCRIPTION"]), 0)
			}
		case "delete":
			delete(f.objects[kind], id)
			respond(true, id, 0)
		}
	}
}

func opennebulaProviderFor(srv *httptest.Server, password string) *OpenNebulaProvider {
	p := NewOpenNebulaProvider(map[string]interface{}{"endpoint": srv.URL + "/RPC2", "username": "oneadmin", "password": password})
	p.api = newRealOpenNebulaAPI(srv.Client(), p.endpoint, p.username, p.password)
	return p
}

func oneArgs(rtype, name string, inputs core.Inputs) core.ResourceArgs {
	return core.ResourceArgs{Type: core.ResourceType(rtype), Name: name, Inputs: inputs}
}

func TestOpenNebulaLifecycleThroughTheRealClient(t *testing.T) {
	fake, srv := newFakeOpenNebula(t)
	p := opennebulaProviderFor(srv, "pw")
	ctx := context.Background()
	mustCreate := func(rtype, name string, inputs core.Inputs) *core.ResourceState {
		t.Helper()
		st, err := p.Create(ctx, oneArgs(rtype, name, inputs))
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		read, err := p.Read(ctx, st.ID, st.ExternalID)
		if err != nil || read == nil {
			t.Fatalf("read %s: %+v, %v", name, read, err)
		}
		return st
	}

	// Declared fields become template attributes; the driver is defaulted.
	vnet := mustCreate("opennebula:vnet", "private-net", core.Inputs{"name": "private-network", "bridge": "br0", "ip_start": "10.0.0.10", "ip_size": 50})
	for _, want := range []string{`NAME="private-network"`, `BRIDGE="br0"`, `VN_MAD="bridge"`, `AR=[TYPE="IP4",IP="10.0.0.10",SIZE="50"]`} {
		if !strings.Contains(fake.lastTemplate, want) {
			t.Errorf("vnet template lacks %s:\n%s", want, fake.lastTemplate)
		}
	}

	image := mustCreate("opennebula:image", "ubuntu", core.Inputs{"name": "ubuntu-22.04", "type": "OS", "path": "/var/lib/one/images/u.qcow2", "size": 10240})
	if ds := fake.objects["image"][mustAtoi(t, image.ExternalID)]["DATASTORE"]; ds != "1" {
		t.Errorf("image went to datastore %s; the default must be the image datastore (1), not the system datastore (0)", ds)
	}
	read, _ := p.Read(ctx, image.ID, image.ExternalID)
	if read.Inputs["type"] != "OS" || fmt.Sprint(read.Inputs["size"]) != "10240" {
		t.Errorf("image read back as %+v", read.Inputs)
	}

	tmpl := mustCreate("opennebula:template", "web-tmpl", core.Inputs{"name": "web-template", "description": `the "web" tier`, "cpu": 2, "memory": 2048})
	if !strings.Contains(fake.lastTemplate, `DESCRIPTION="the \"web\" tier"`) {
		t.Errorf("quotes in a value must be escaped:\n%s", fake.lastTemplate)
	}

	// A VM defined by its own fields.
	vm := mustCreate("opennebula:vm", "web-01", core.Inputs{"cpu": 1, "memory": 1024, "template": `CONTEXT=[NETWORK="YES"]`})
	if !strings.Contains(fake.lastTemplate, `NAME="web-01"`) || !strings.Contains(fake.lastTemplate, `CONTEXT=[NETWORK="YES"]`) {
		t.Errorf("vm template:\n%s", fake.lastTemplate)
	}
	read, _ = p.Read(ctx, vm.ID, vm.ExternalID)
	if read.Inputs["cpu"] != 1 || read.Inputs["memory"] != 1024 || read.Outputs["ip"] != "192.0.2.10" {
		t.Errorf("vm read back as %+v / %+v", read.Inputs, read.Outputs)
	}

	// A VM instantiated from the registered template, with memory overridden.
	fromTmpl := mustCreate("opennebula:vm", "web-02", core.Inputs{"template_id": tmpl.Outputs["id"], "memory": 4096})
	read, _ = p.Read(ctx, fromTmpl.ID, fromTmpl.ExternalID)
	if read.Inputs["name"] != "web-02" || read.Inputs["cpu"] != 2 || read.Inputs["memory"] != 4096 {
		t.Errorf("instantiated vm read back as %+v", read.Inputs)
	}

	// Rename: only the rename call is made.
	fake.calls = nil
	vmRead, _ := p.Read(ctx, vm.ID, vm.ExternalID)
	if _, err := p.Update(ctx, vmRead, oneArgs("opennebula:vm", "web-01", core.Inputs{"name": "web-01b", "cpu": 1, "memory": 1024})); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if joined := strings.Join(fake.calls, ","); strings.Contains(joined, "resize") || !strings.Contains(joined, "one.vm.rename") {
		t.Errorf("a rename made these calls: %s", joined)
	}
	// A resize of a running VM is refused by OpenNebula; the reason and the
	// way forward reach the user.
	vmRead, _ = p.Read(ctx, vm.ID, vm.ExternalID)
	_, err := p.Update(ctx, vmRead, oneArgs("opennebula:vm", "web-01", core.Inputs{"name": "web-01b", "cpu": 1, "memory": 2048}))
	if err == nil || !strings.Contains(err.Error(), "powered off") {
		t.Errorf("resizing a running VM should explain what to do, got %v", err)
	}

	// Delete everything. A terminated VM stays in OpenNebula's database in
	// state DONE and must read as gone.
	for _, st := range []*core.ResourceState{vm, fromTmpl, tmpl, image, vnet} {
		if err := p.Delete(ctx, st); err != nil {
			t.Fatalf("delete %s: %v", st.ID, err)
		}
		if gone, err := p.Read(ctx, st.ID, st.ExternalID); err != nil || gone != nil {
			t.Errorf("%s after delete: %+v, %v", st.ID, gone, err)
		}
		if err := p.Delete(ctx, st); err != nil {
			t.Errorf("deleting %s twice: %v", st.ID, err)
		}
	}
}

func mustAtoi(t *testing.T, s string) int {
	t.Helper()
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		t.Fatalf("%q is not a number", s)
	}
	return n
}

func TestOpenNebulaProblemsAreExplained(t *testing.T) {
	_, srv := newFakeOpenNebula(t)
	ctx := context.Background()

	bad := opennebulaProviderFor(srv, "wrong")
	_, err := bad.Create(ctx, oneArgs("opennebula:vnet", "n", core.Inputs{"bridge": "br0"}))
	if err == nil || !strings.Contains(err.Error(), "couldn't be authenticated") || !strings.Contains(err.Error(), "username and password") {
		t.Errorf("a refused login must be explained, got %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "wrong") {
		t.Errorf("error leaks the password: %v", err)
	}

	p := opennebulaProviderFor(srv, "pw")
	if _, err := p.Create(ctx, oneArgs("opennebula:vm", "empty", nil)); err == nil || !strings.Contains(err.Error(), "template_id") {
		t.Errorf("a VM with nothing to build from should be refused before calling the API, got %v", err)
	}
	if _, err := p.Create(ctx, oneArgs("opennebula:vm", "x", core.Inputs{"template_id": 999})); err == nil || !strings.Contains(err.Error(), "Error getting") {
		t.Errorf("OpenNebula's reason should reach the user, got %v", err)
	}

	if _, err := NewOpenNebulaProvider(nil).Create(ctx, oneArgs("opennebula:vnet", "n", nil)); err == nil || !strings.Contains(err.Error(), "required") {
		t.Errorf("missing credentials should be refused, got %v", err)
	}

	// The endpoint is unreachable: the error names it but not the session.
	down := NewOpenNebulaProvider(map[string]interface{}{"endpoint": "http://127.0.0.1:1/RPC2", "username": "oneadmin", "password": "s3cr3t"})
	_, err = down.Create(ctx, oneArgs("opennebula:vnet", "n", core.Inputs{"bridge": "br0"}))
	if err == nil || !strings.Contains(err.Error(), "127.0.0.1:1") || strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("unreachable endpoint: %v", err)
	}
}

func TestXMLRPCCodec(t *testing.T) {
	doc, err := xmlrpcEncode("one.vm.allocate", "user:pa<ss", `NAME="a&b"`, 7, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<methodName>one.vm.allocate</methodName>", "<string>user:pa&lt;ss</string>", "a&amp;b", "<int>7</int>", "<boolean>1</boolean>"} {
		if !strings.Contains(string(doc), want) {
			t.Errorf("encoded call lacks %s:\n%s", want, doc)
		}
	}
	if _, err := xmlrpcEncode("m", 1.5); err == nil {
		t.Error("an unsupported parameter type must be an error")
	}

	values, err := xmlrpcDecode([]byte(`<methodResponse><params><param><value><array><data>
		<value><boolean>1</boolean></value><value><string>&lt;VM/&gt;</string></value><value><i4>0</i4></value><value>bare</value>
		</data></array></value></param></params></methodResponse>`))
	if err != nil || len(values) != 4 || values[0] != true || values[1] != "<VM/>" || values[2] != 0 || values[3] != "bare" {
		t.Errorf("decoded %#v, %v", values, err)
	}

	_, err = xmlrpcDecode([]byte(`<methodResponse><fault><value><struct>
		<member><name>faultCode</name><value><int>-501</int></value></member>
		<member><name>faultString</name><value><string>Parse error</string></value></member>
		</struct></value></fault></methodResponse>`))
	if err == nil || !strings.Contains(err.Error(), "Parse error") {
		t.Errorf("a fault should carry its message, got %v", err)
	}
	if _, err := xmlrpcDecode([]byte("<html>proxy error</html>")); err == nil {
		t.Error("a non-XML-RPC body must be an error")
	}
}
