package lang

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mustFormat(t *testing.T, src string) string {
	t.Helper()
	out, errs := Format(src, "test.scute")
	if len(errs) > 0 {
		t.Fatalf("Format: %v", errs)
	}
	return out
}

func TestFormatKeepsEverythingThatMatters(t *testing.T) {
	src := `# important comment about prod
mark app string: "web"   # the application
mark n number: 2

/* modules */
snack "mon" from "./mon.snack" export "monitoring"
  replicas: n
end

spawn "proxmox:vm" as "api"
  # sizing
  image: "#{app}:#{env("TAG") | "latest"}"
  count: (n + 1) * 2
  note:  "literal \#{not} an interpolation, a \"quote\" and a \\ backslash"
  needs: @mon, @db
  when not (n > 1)
    limits:
      cpu: "1"   # one core
    end
  else
    cpu: -n
  end
  # last word
end
# end of file
`
	out := mustFormat(t, src)

	for _, want := range []string{
		"# important comment about prod",
		"# the application",
		"/* modules */",
		`snack "mon" from "./mon.snack" export "monitoring"`,
		`"#{app}:#{env("TAG") | "latest"}"`,
		"(n + 1) * 2",
		`\#{not}`,
		`\"quote\"`,
		"needs: @mon, @db",
		"when not (n > 1)",
		"# one core",
		"# sizing",
		"# last word",
		"# end of file",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("formatted output lost %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "#{...}") {
		t.Errorf("interpolation replaced by a placeholder:\n%s", out)
	}

	// Formatting twice changes nothing more.
	if again := mustFormat(t, out); again != out {
		t.Errorf("not idempotent:\n--- first\n%s\n--- second\n%s", out, again)
	}
}

func TestFormatAlignsMarksAndFields(t *testing.T) {
	out := mustFormat(t, "mark app string: \"web\"\nmark replicas number: 3\nmark debug bool: false\n\nhabitat \"k\"\n  a: 1\n  longer_key: 2\nend\n")
	want := "mark app      string: \"web\"\nmark replicas number: 3\nmark debug    bool:   false\n\nhabitat \"k\"\n  a:          1\n  longer_key: 2\nend\n"
	if out != want {
		t.Errorf("got:\n%s\nwant:\n%s", out, want)
	}
}

func TestFormatKeepsCommentsAroundElseAndEnd(t *testing.T) {
	src := "spawn \"p:t\" as \"a\"\n  when true\n    x: 1\n  # about the else branch\n  else\n    x: 2\n  end  # when done\n  # before the last end\nend  # spawn done\n"
	out := mustFormat(t, src)
	for _, want := range []string{"# about the else branch", "# when done", "# before the last end", "# spawn done"} {
		if !strings.Contains(out, want) {
			t.Errorf("lost %q:\n%s", want, out)
		}
	}
}

func TestFormatRefusesRatherThanLosingAComment(t *testing.T) {
	src := "signal \"s\"\n  # why this value\n  value: 1\nend\n"
	out, errs := Format(src, "test.scute")
	if len(errs) == 0 {
		t.Fatalf("expected a refusal, got:\n%s", out)
	}
	if out != src {
		t.Error("on refusal Format must return the original text")
	}
}

func TestFormatPreservesMeaningOfShippedExamples(t *testing.T) {
	matches, _ := filepath.Glob(filepath.Join("..", "..", "examples", "*", "*.scute"))
	if len(matches) == 0 {
		t.Skip("no examples found")
	}
	for _, file := range matches {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		out, errs := Format(string(src), file)
		if len(errs) > 0 {
			t.Logf("%s: left unchanged (%v)", file, errs[0])
			continue
		}
		before, _ := ParseFile(string(src), file)
		after, perrs := ParseFile(out, file)
		if len(perrs) > 0 || !sameProgram(before, after) {
			t.Errorf("%s: formatting changed the program", file)
		}
		if strings.Count(out, "#")+strings.Count(out, "//") < len(before.Comments) {
			t.Errorf("%s: comments went missing", file)
		}
	}
}
