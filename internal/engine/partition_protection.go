package engine

import (
	"regexp"
	"strconv"
	"strings"
)

var (
	partitionColumn     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	partitionComparison = regexp.MustCompile(`^(?:id|[A-Za-z_][A-Za-z0-9_]{0,60}_id)[ \t]*(?:=|<>|!=|<=|>=|<|>)[ \t]*(-?[0-9]{1,19})$`)
)

// SafePartitionProtection accepts a deliberately small subset of protections
// that can be evaluated independently on each worker for the same identity.
// Keep the original SQL intact: tokenizing away comments or normalizing string
// literals could admit a different expression from the one DuckDB executes.
func SafePartitionProtection(p Protection) bool {
	if p.Filter != "" && !safePartitionFilter(p.Filter) {
		return false
	}
	for col, expr := range p.Masks {
		if !partitionColumn.MatchString(col) {
			return false
		}
		// Match policy.maskSQL's typed null preset for this exact column.
		if expr != "CASE WHEN false THEN "+quoteIdent(col)+" END" && !partitionInteger(expr) {
			return false
		}
	}
	return true
}

func safePartitionFilter(expr string) bool {
	// RLS encloses each matching rule in one pair of parentheses.
	expr = strings.Trim(expr, " \t")
	if strings.HasPrefix(expr, "(") && strings.HasSuffix(expr, ")") {
		expr = strings.Trim(expr[1:len(expr)-1], " \t")
	}
	// Quoting distinguishes a boolean column from volatile SQL keywords.
	if len(expr) >= 3 && expr[0] == '"' && expr[len(expr)-1] == '"' {
		return partitionColumn.MatchString(expr[1 : len(expr)-1])
	}
	switch expr {
	case "TRUE", "true", "FALSE", "false":
		return true
	}
	m := partitionComparison.FindStringSubmatch(expr)
	return m != nil && partitionInteger(m[1])
}

func partitionInteger(s string) bool {
	n, err := strconv.ParseInt(s, 10, 64)
	return err == nil && strconv.FormatInt(n, 10) == s
}
