package policy

import (
	"fmt"

	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/loader"
)

// Strings returns every string written in the policy and data files, with
// where it is: the first file and line for a rule, "data" for data files.
func Strings(files []string) (map[string]string, error) {
	loaded, err := loader.NewFileLoader().All(files)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, m := range loaded.Modules {
		ast.WalkTerms(m.Parsed, func(t *ast.Term) bool {
			if s, ok := t.Value.(ast.String); ok {
				if _, seen := out[string(s)]; !seen && t.Location != nil {
					out[string(s)] = fmt.Sprintf("%s:%d", t.Location.File, t.Location.Row)
				}
			}
			return false
		})
	}
	var walk func(any)
	add := func(s string) {
		if _, seen := out[s]; !seen {
			out[s] = "data"
		}
	}
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			add(v)
		case []any:
			for _, x := range v {
				walk(x)
			}
		case map[string]any:
			for k, x := range v {
				add(k)
				walk(x)
			}
		}
	}
	walk(map[string]any(loaded.Documents))
	return out, nil
}
