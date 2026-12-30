package engine

import "testing"

func TestSafePartitionProtection(t *testing.T) {
	const role = `"visible"`
	const typedNull = `CASE WHEN false THEN "amount" END`
	for _, p := range []Protection{
		{}, {Isolate: true},
		{Filter: role},
		{Filter: "(" + role + ")", Isolate: true, Masks: map[string]string{"amount": typedNull}},
		{Filter: "FALSE"}, {Filter: `"enabled"`}, {Filter: "(id >= -9223372036854775808)"},
		{Filter: "tenant_id=7", Masks: map[string]string{"amount": "-3", "id": "0"}},
	} {
		if !SafePartitionProtection(p) {
			t.Errorf("rejected %+v", p)
		}
	}
	for _, expr := range []string{
		" ", "()", "((visible))", "random() > 0.5", "now()", "current_timestamp", "CURRENT_DATE = 1",
		"localtime", "today()", "visible()", "allowed(id)", "id = (SELECT 1)", "EXISTS (SELECT 1)",
		"id = 1 AND visible", "visible OR true", "id + 1 = 2", "id = 9223372036854775808",
		"visible -- comment", "id/*x*/=1", "id = 1; SELECT 1", "visible\x00", "id = '1'",
		"NOT list_contains(getvariable('curral_roles'), 'restricted''') OR visible",
		"NOT list_contains(getvariable('curral_roles'), $$restricted$$) OR visible",
		"NOT list_contains(getvariable('curral_user'), 'restricted') OR visible",
		"NOT list_contains(getvariable('curral_roles'), 'restricted') OR random()",
		role + " OR true", "(" + role + ") OR (visible)", "('visible')", "'x' OR visible",
	} {
		if SafePartitionProtection(Protection{Filter: expr, Isolate: true, Masks: map[string]string{"amount": typedNull}}) {
			t.Errorf("accepted filter %q", expr)
		}
	}
	for _, expr := range []string{
		"", "random()", "current_timestamp", "udf(amount)", "(SELECT 0)", "amount + 1",
		"0 --", "0/*x*/", "0; SELECT 1", "0\x00", "'0'", "1e3", "9223372036854775808",
		`CASE WHEN false THEN "id" END`, `CASE WHEN false THEN "amount" ELSE random() END`,
		typedNull + " /*x*/", typedNull + " || 'x'",
	} {
		if SafePartitionProtection(Protection{Filter: role, Masks: map[string]string{"id": "0", "amount": expr}}) {
			t.Errorf("accepted mask %q", expr)
		}
	}
	if SafePartitionProtection(Protection{Masks: map[string]string{`a"b`: `CASE WHEN false THEN "a""b" END`}}) {
		t.Error("accepted non-simple mask column")
	}
}
