package core

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// The Scute evaluator cannot know two kinds of value: a field of another
// resource, and a secret. It leaves a placeholder for each and the engine
// fills them in:
//
//	${proxmox:pool::ns.name}   a field of another resource
//	${secret:db.password}      a secret
var (
	refPattern    = regexp.MustCompile(`\$\{([^:{}\s]+:[^:{}\s]+)::([^.{}\s]+)\.([^{}\s]+)\}`)
	secretPattern = regexp.MustCompile(`\$\{secret:([^{}\s]+)\}`)
)

// SecretResolver returns the value of a secret by key.
type SecretResolver func(key string) (string, error)

// ContainsSecret reports whether v, or anything nested in it, holds a secret
// placeholder.
func ContainsSecret(v interface{}) bool {
	found := false
	walkStrings(v, func(s string) interface{} {
		if secretPattern.MatchString(s) {
			found = true
		}
		return s
	})
	return found
}

// SecretKeys returns the distinct secret keys referenced anywhere in v.
func SecretKeys(v interface{}) []string {
	seen := map[string]bool{}
	walkStrings(v, func(s string) interface{} {
		for _, m := range secretPattern.FindAllStringSubmatch(s, -1) {
			seen[m[1]] = true
		}
		return s
	})
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ResolveSecrets returns a copy of v with every secret placeholder replaced
// by its value. It fails on the first secret that cannot be resolved.
func ResolveSecrets(v interface{}, resolve SecretResolver) (interface{}, error) {
	var firstErr error
	out := walkStrings(v, func(s string) interface{} {
		if !secretPattern.MatchString(s) {
			return s
		}
		if resolve == nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("secret %q is referenced but no secrets store is configured", secretPattern.FindStringSubmatch(s)[1])
			}
			return s
		}
		return secretPattern.ReplaceAllStringFunc(s, func(match string) string {
			key := secretPattern.FindStringSubmatch(match)[1]
			val, err := resolve(key)
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("secret %q: %w", key, err)
				}
				return match
			}
			return val
		})
	})
	if firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// walkStrings returns a deep copy of v with fn applied to every string in it.
// fn may return a non-string to replace the whole value.
func walkStrings(v interface{}, fn func(string) interface{}) interface{} {
	switch t := v.(type) {
	case string:
		return fn(t)
	case map[string]interface{}:
		out := make(map[string]interface{}, len(t))
		for k, val := range t {
			out[k] = walkStrings(val, fn)
		}
		return out
	case Inputs:
		out := make(Inputs, len(t))
		for k, val := range t {
			out[k] = walkStrings(val, fn)
		}
		return out
	case Outputs:
		out := make(Outputs, len(t))
		for k, val := range t {
			out[k] = walkStrings(val, fn)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(t))
		for i, val := range t {
			out[i] = walkStrings(val, fn)
		}
		return out
	default:
		return v
	}
}

// refSource supplies values for references while a plan or apply walks the
// graph in dependency order.
type refSource struct {
	// desired holds the already-resolved inputs of every resource visited so
	// far.
	desired map[ResourceID]Inputs
	// state is the recorded state, which carries provider outputs.
	state *StackState
}

func newRefSource(state *StackState) *refSource {
	return &refSource{desired: make(map[ResourceID]Inputs), state: state}
}

// lookup finds the value of id.field: first among the resource's declared
// inputs, then among the outputs and inputs recorded in state.
func (r *refSource) lookup(id ResourceID, field string) (interface{}, bool) {
	path := strings.Split(field, ".")
	if in, ok := r.desired[id]; ok {
		if v, ok := dig(map[string]interface{}(in), path); ok {
			return v, true
		}
	}
	if r.state != nil {
		if rs := r.state.Resources[id]; rs != nil {
			if v, ok := dig(map[string]interface{}(rs.Outputs), path); ok {
				return v, true
			}
			if _, declared := r.desired[id]; !declared {
				if v, ok := dig(map[string]interface{}(rs.Inputs), path); ok {
					return v, true
				}
			}
		}
	}
	return nil, false
}

func dig(m map[string]interface{}, path []string) (interface{}, bool) {
	var cur interface{} = m
	for _, key := range path {
		switch t := cur.(type) {
		case map[string]interface{}:
			v, ok := t[key]
			if !ok {
				return nil, false
			}
			cur = v
		case Inputs:
			v, ok := t[key]
			if !ok {
				return nil, false
			}
			cur = v
		case Outputs:
			v, ok := t[key]
			if !ok {
				return nil, false
			}
			cur = v
		default:
			return nil, false
		}
	}
	// A value that is itself still a placeholder is not a value yet.
	if s, ok := cur.(string); ok && refPattern.MatchString(s) {
		return nil, false
	}
	return cur, true
}

// resolveRefs returns a copy of inputs with every resolvable reference
// replaced, and the list of references that have no value yet (for example an
// output of a resource that has not been created).
func (r *refSource) resolveRefs(inputs Inputs) (Inputs, []string) {
	var pending []string
	seen := map[string]bool{}
	out := walkStrings(inputs, func(s string) interface{} {
		matches := refPattern.FindAllStringSubmatchIndex(s, -1)
		if matches == nil {
			return s
		}
		// A string that is exactly one reference takes the referenced value's
		// type, so a number stays a number.
		if len(matches) == 1 && matches[0][0] == 0 && matches[0][1] == len(s) {
			m := refPattern.FindStringSubmatch(s)
			if v, ok := r.lookup(ResourceID(m[1]+"::"+m[2]), m[3]); ok {
				return v
			}
			if !seen[s] {
				seen[s] = true
				pending = append(pending, s)
			}
			return s
		}
		return refPattern.ReplaceAllStringFunc(s, func(match string) string {
			m := refPattern.FindStringSubmatch(match)
			if v, ok := r.lookup(ResourceID(m[1]+"::"+m[2]), m[3]); ok {
				return fmt.Sprint(v)
			}
			if !seen[match] {
				seen[match] = true
				pending = append(pending, match)
			}
			return match
		})
	})
	resolved, _ := out.(Inputs)
	sort.Strings(pending)
	return resolved, pending
}

// record remembers a resource's resolved inputs so later resources can refer
// to them.
func (r *refSource) record(id ResourceID, inputs Inputs) { r.desired[id] = inputs }
