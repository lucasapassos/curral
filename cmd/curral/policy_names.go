package main

import (
	"context"
	"log/slog"
	"maps"
	"slices"

	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/policy"
)

// warnPolicyNames points at table and schema names in the policy and data
// files that are spelled in another way than the policy input spells them: a
// rule that compares the text would not match, and a deny rule would let the
// table through. It is a hint, so a catalog that cannot be listed is not an
// error here.
func warnPolicyNames(ctx context.Context, files []string, eng *engine.Engine, log *slog.Logger) {
	written, err := policy.Strings(files)
	if err != nil {
		log.Warn("policy names not checked", "err", err)
		return
	}
	found, err := eng.MisspelledNames(ctx, slices.Sorted(maps.Keys(written)))
	if err != nil {
		log.Warn("policy names not checked against the catalog", "err", err)
		return
	}
	for _, n := range found {
		log.Warn("policy spells a name in another way than input.tables and input.targets do: a rule comparing the text will not match, unless it ignores case and quotes as same_object in examples/policy.rego does",
			"written", n.Written, "input_has", n.Actual, "at", written[n.Written])
	}
}
