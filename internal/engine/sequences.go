package engine

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	duckdb "github.com/duckdb/duckdb-go/v2"
)

// An empty entry means a call whose sequence name cannot be attributed.
func sequenceCalls(query string) []string {
	if !strings.Contains(strings.ToLower(query), "nextval") {
		return nil
	}
	tokens, ok := tokenize(query)
	if !ok {
		return []string{""}
	}
	var names []string
	for i, tok := range tokens {
		if (tok.kind != tokWord && tok.kind != tokQuoted) || foldIdentifier(tok.text) != "nextval" ||
			!hasPunct(tokens, i+1, "(") {
			continue
		}
		if hasPunct(tokens, i+3, ")") && tokens[i+2].kind == tokString {
			names = append(names, tokens[i+2].text)
		} else {
			names = append(names, "")
		}
	}
	return names
}

func (e *Engine) inspectSequences(ctx context.Context, c *duckdb.Conn, query string, insp *Inspection) {
	names := uniq(sequenceCalls(query))
	for _, name := range names {
		tokens, lexOK := tokenize(name)
		cur := cursor{toks: tokens}
		parts, ok := cur.name()
		if !lexOK || !ok || cur.i != len(tokens) {
			insp.Resolved = false
			continue
		}
		qualified := [3]string(e.qualifyParts(parts, insp.Database))
		candidates := [][3]string{qualified}
		if len(parts) == 1 {
			candidates = append(candidates, [3]string{"temp", "main", parts[0]})
		} else if len(parts) == 2 {
			candidates = append(candidates, [3]string{insp.Database, parts[0], parts[1]})
		}
		var found []string
		for _, candidate := range slices.Compact(candidates) {
			target, err := e.sequenceTarget(ctx, c, candidate)
			if err != nil {
				insp.Resolved = false
			}
			if target != "" {
				found = append(found, target)
			}
		}
		if len(found) == 0 {
			insp.Resolved = false
		}
		insp.Targets = append(insp.Targets, found...)
	}
}

func (e *Engine) sequenceTarget(ctx context.Context, c *duckdb.Conn, name [3]string) (string, error) {
	// The filter below keeps the scan out of other catalogs.
	if e.IsRemote(formatCatalogName(name)) {
		release, err := e.acquireMetadata(ctx)
		if err != nil {
			return "", err
		}
		defer release()
	}
	raw, err := scalarString(ctx, c, `SELECT coalesce(system.main.to_json(system.main.list([database_name, schema_name, sequence_name]))::VARCHAR, '[]')
		FROM system.main.duckdb_sequences()
		WHERE database_name = $1
		  AND system.main.translate(schema_name, 'ABCDEFGHIJKLMNOPQRSTUVWXYZ', 'abcdefghijklmnopqrstuvwxyz') = $2
		  AND system.main.translate(sequence_name, 'ABCDEFGHIJKLMNOPQRSTUVWXYZ', 'abcdefghijklmnopqrstuvwxyz') = $3`,
		name[0], foldIdentifier(name[1]), foldIdentifier(name[2]))
	if err != nil {
		return "", err
	}
	var matches [][3]string
	if err := json.Unmarshal([]byte(raw), &matches); err != nil {
		return "", err
	}
	if len(matches) == 1 {
		return e.policyName(matches[0]), nil
	}
	return "", nil
}
