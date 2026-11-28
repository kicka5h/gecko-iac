package cmd

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/gecko-iac/gecko/internal/lang"
)

// Every scaffold `gecko hatch` can produce must parse and evaluate, and its
// values must be clean.
func TestHatchScaffoldsAreValid(t *testing.T) {
	for name := range providerFactories {
		src := generateScuteStack("demo", []string{name}, "dev", "local")
		file := filepath.Join(t.TempDir(), "main.scute")

		prog, errs := lang.ParseFile(src, file)
		if len(errs) > 0 {
			t.Errorf("%s scaffold does not parse: %v", name, errs[0])
			continue
		}
		result, errs := lang.NewEvaluator(file).Eval(prog)
		if len(errs) > 0 {
			t.Errorf("%s scaffold does not evaluate: %v", name, errs[0])
			continue
		}
		for _, r := range result.Resources {
			for key, value := range r.Args.Inputs {
				if s, ok := value.(string); ok && strings.Contains(s, "`") {
					t.Errorf("%s scaffold: %s.%s contains a stray backtick: %q", name, r.Name, key, s)
				}
			}
		}
		if problems := checkAgainstProviders(result); len(problems) > 0 {
			t.Errorf("%s scaffold fails provider validation: %v", name, problems[0])
		}
	}
}
