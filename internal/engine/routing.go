package engine

import (
	"crypto/sha256"
	"encoding/binary"
)

// RoutingShape groups similar reads for optional gateway statistics only.
// It cannot establish equivalence, permissions, cache contents or SQL safety.
// Bound lexer allocations independently of the accepted request size.
func RoutingShape(sql string) ([32]byte, bool) {
	if len(sql) > 8192 {
		return [32]byte{}, false
	}
	tokens, ok := tokenize(sql)
	if !ok || len(tokens) == 0 {
		return [32]byte{}, false
	}
	buf := make([]byte, 0, len(sql))
	for i, t := range tokens {
		value := t.text
		switch t.kind {
		case tokWord:
			if t.up != "" {
				value = t.up
			}
		case tokNumber, tokString:
			value = ""
		case tokPunct:
			if value == ";" {
				if i == 0 || i != len(tokens)-1 {
					return [32]byte{}, false
				}
				continue
			}
		}
		buf = append(buf, byte(t.kind))
		buf = binary.AppendUvarint(buf, uint64(len(value)))
		buf = append(buf, value...)
	}
	return sha256.Sum256(buf), true
}
