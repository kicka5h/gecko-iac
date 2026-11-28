// Package policy holds checks on the code base itself.
package policy

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var urlPattern = regexp.MustCompile(`https?://([A-Za-z0-9.-]+)`)

// allowedHosts are names that may appear in runtime code: they are only
// printed or documented, never contacted.
var allowedHosts = map[string]string{
	"gecko-iac.dev": "project homepage shown in help text",
	"no-color.org":  "reference in a comment",
}

// reservedSuffixes are names that cannot belong to a real third party.
var reservedSuffixes = []string{
	".example", ".example.com", ".example.org", ".example.net",
	".local", ".internal", ".invalid", ".test", ".localhost", ".svc",
}

func isPlaceholder(host string) bool {
	host = strings.ToLower(strings.TrimRight(host, "."))
	switch host {
	case "localhost", "example.com", "example.org", "example.net":
		return true
	}
	if !strings.Contains(host, ".") {
		return true // a bare name such as "host" in a usage string
	}
	for _, suffix := range reservedSuffixes {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// Gecko must not depend on any outside platform. Outside provider
// implementations, whose whole job is to talk to one service, runtime code
// may not name a third-party host: every network destination comes from the
// user's configuration.
func TestRuntimeCodeNamesNoThirdPartyHosts(t *testing.T) {
	root := filepath.Join("..", "..")
	var checked int
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			switch {
			case rel == "providers", rel == ".git", rel == "wiki", rel == "examples", rel == "scripts", rel == ".github":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		checked++
		for i, line := range strings.Split(string(data), "\n") {
			for _, m := range urlPattern.FindAllStringSubmatch(line, -1) {
				host := m[1]
				if isPlaceholder(host) {
					continue
				}
				if _, ok := allowedHosts[strings.ToLower(host)]; ok {
					continue
				}
				t.Errorf("%s:%d names the host %q. Runtime code outside providers/ must not depend on a third-party "+
					"service; take the address from configuration, or add it to allowedHosts with a reason if it is never contacted",
					rel, i+1, host)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("no source files were checked; the test is looking in the wrong place")
	}
}
