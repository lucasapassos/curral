package engine

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
)

func TestExplainWriteAuthorization(t *testing.T) {
	e := newEngine(t, Options{})
	req := Request{SQL: "EXPLAIN INSERT INTO orders VALUES (3, 1)"}
	insp, _, err := run(e, req, func(context.Context, Inspection) error { return ErrForbidden })
	if !errors.Is(err, ErrForbidden) || insp.StatementType != "INSERT" || !insp.Resolved ||
		!slices.Equal(insp.Targets, []string{"sales.main.orders"}) {
		t.Fatalf("inspection=%+v err=%v", insp, err)
	}
	_, plan, err := run(e, req, allowAll)
	if err != nil || len(plan) == 0 || len(plan[0]) != 2 {
		t.Fatalf("plan=%v err=%v", plan, err)
	}
	_, rows, err := run(e, Request{SQL: "SELECT count(*) FROM orders"}, allowAll)
	if err != nil || len(rows) != 1 || rows[0][0] != int64(2) {
		t.Fatalf("rows=%v err=%v", rows, err)
	}

	req.SQL = "EXPLAIN ANALYZE INSERT INTO orders VALUES (3, 1)"
	insp, plan, err = run(e, req, allowAll)
	if err != nil || len(plan) == 0 || len(plan[0]) != 2 || insp.StatementType != "INSERT" ||
		!slices.Equal(insp.Targets, []string{"sales.main.orders"}) {
		t.Fatalf("analyzed plan=%v inspection=%+v err=%v", plan, insp, err)
	}
	_, rows, err = run(e, Request{SQL: "SELECT count(*) FROM orders WHERE id = 3"}, allowAll)
	if err != nil || len(rows) != 1 || rows[0][0] != int64(1) {
		t.Fatalf("analyzed insert rows=%v err=%v", rows, err)
	}
}

func TestStripExplain(t *testing.T) {
	const body = "SELECT 'café', \"id\" FROM orders"
	for _, tc := range []struct {
		prefix  string
		analyze bool
	}{
		{"EXPLAIN ", false},
		{"EXPLAIN ANALYZE ", true},
		{"EXPLAIN ANALYSE ", true},
		{"EXPLAIN (ANALYSE) ", true},
		{"EXPLAIN (FORMAT JSON) ", false},
		{"EXPLAIN (ANALYZE, FORMAT JSON) ", true},
		{"EXPLAIN (FORMAT JSON, ANALYZE) ", true},
	} {
		if inner, analyze, ok := stripExplain(tc.prefix + body); !ok || inner != body || analyze != tc.analyze {
			t.Errorf("%q: inner=%q analyze=%v ok=%v", tc.prefix, inner, analyze, ok)
		}
	}
	for _, sql := range []string{
		`EXPLAIN ("analyze") SELECT 1`,
		"EXPLAIN -- note\rSELECT 1",
		"EXPLAIN (ANALYZE\u00a0) SELECT 1",
		"EXPLAIN (ANALYZE TRUE) SELECT 1",
		"EXPLAIN (ANALYZE, ANALYSE) SELECT 1",
		"EXPLAIN (FORMAT JSON, FORMAT JSON) SELECT 1",
		"EXPLAIN (FORMAT TEXT) SELECT 1",
		"EXPLAIN (FORMAT JSON,) SELECT 1",
		"EXPLAIN (FORMAT JSON SELECT 1",
		"EXPLAIN (FORMAT JSON)",
		"EXPLAIN ANALYZE (FORMAT JSON) SELECT 1",
		"EXPLAIN EXPLAIN SELECT 1",
		"EXPLAIN BEGIN",
	} {
		if inner, analyze, ok := stripExplain(sql); ok || inner != "" || analyze {
			t.Errorf("%q: inner=%q analyze=%v ok=%v", sql, inner, analyze, ok)
		}
	}
}

func TestExplainOptionsAuthorization(t *testing.T) {
	e := newEngine(t, Options{})
	for _, tc := range []struct{ sql, wantType string }{
		{"EXPLAIN (FORMAT JSON) SELECT * FROM orders", "EXPLAIN"},
		{"EXPLAIN (ANALYSE) SELECT 1", "SELECT"},
		{"EXPLAIN (FORMAT JSON, ANALYZE) SELECT 1", "SELECT"},
		{"EXPLAIN (ANALYZE, FORMAT JSON) SELECT 1", "SELECT"},
	} {
		insp, _, err := run(e, Request{SQL: tc.sql}, func(context.Context, Inspection) error { return ErrForbidden })
		if !errors.Is(err, ErrForbidden) || !insp.Resolved || insp.StatementType != tc.wantType {
			t.Errorf("%q: inspection=%+v err=%v", tc.sql, insp, err)
		}
	}
	for _, sql := range []string{
		`EXPLAIN ("analyze") SELECT 1`,
		"EXPLAIN (ANALYZE\u00a0) SELECT 1",
		"EXPLAIN -- note\rSELECT 1",
	} {
		_, _, err := run(e, Request{SQL: sql}, func(context.Context, Inspection) error {
			t.Errorf("%q reached authorization", sql)
			return ErrDryRun
		})
		if !errors.Is(err, ErrForbidden) {
			t.Errorf("%q: err=%v", sql, err)
		}
	}
}

func TestWriteTargetPrefixes(t *testing.T) {
	for _, tc := range []struct {
		sql, verb string
		targets   [][]string
	}{
		{"WITH update AS (SELECT 1) UPDATE sales.main.orders SET id = 0 WHERE false", "UPDATE", [][]string{{"sales", "main", "orders"}}},
		{"WITH truncate AS (SELECT 1) DELETE FROM sales.main.orders WHERE false", "DELETE", [][]string{{"sales", "main", "orders"}}},
		{"WITH RECURSIVE x(i) AS MATERIALIZED (SELECT (1)), y AS NOT MATERIALIZED (SELECT i FROM x) DELETE FROM orders", "DELETE", [][]string{{"orders"}}},
		{"UPDATE orders AS update SET id = 0", "UPDATE", [][]string{{"orders"}}},
		{`UPDATE "only" SET id = 0`, "UPDATE", [][]string{{"only"}}},
		{`DROP MACRO "table"`, "DROP", [][]string{{"table"}}},
		{"ALTER TABLE orders RENAME TO renamed", "ALTER", [][]string{{"orders"}, {"renamed"}}},
	} {
		verb, targets, _, ok := writeTargets(tc.sql)
		if !ok || verb != tc.verb || !reflect.DeepEqual(targets, tc.targets) {
			t.Errorf("%q: verb=%q targets=%v ok=%v", tc.sql, verb, targets, ok)
		}
	}

	for _, sql := range []string{
		"UPDATE\u00a0orders SET id = 0",
		"UPDATE -- note\rorders SET id = 0",
		"SELECT 1; UPDATE orders SET id = 0",
		"WITH x AS (SELECT 1), UPDATE orders SET id = 0",
		"WITH x AS (SELECT 1) SELECT update FROM orders",
		"WITH x(a b) AS (SELECT 1) DELETE FROM orders",
		"DROP MACRO TABLE report",
		"COMMENT ON MACRO TABLE report IS 'x'",
		"UPDATE ONLY orders SET id = 0",
		"ALTER TABLE ONLY orders ADD COLUMN z INT",
		"DELETE FROM ONLY orders",
		"ALTER TABLE orders RENAME TO",
		"DROP TABLE orders extra",
	} {
		if _, targets, reads, ok := writeTargets(sql); ok || len(targets) != 0 || len(reads) != 0 {
			t.Errorf("%q: targets=%v reads=%v ok=%v", sql, targets, reads, ok)
		}
	}
}

func TestUncertainWriteFailsBeforeAuthorization(t *testing.T) {
	e := newEngine(t, Options{})
	for _, sql := range []string{
		"UPDATE\u00a0orders SET id = 0 WHERE false",
		"UPDATE -- note\rorders SET id = 0 WHERE false",
	} {
		_, _, err := run(e, Request{SQL: sql}, func(context.Context, Inspection) error {
			t.Errorf("%q reached authorization", sql)
			return ErrDryRun
		})
		if !errors.Is(err, ErrForbidden) {
			t.Errorf("%q: err=%v", sql, err)
		}
	}
}

func TestCTEWriteInspection(t *testing.T) {
	e := newEngine(t, Options{})
	for _, tc := range []struct{ sql, verb string }{
		{"WITH update AS (SELECT 1) UPDATE orders SET id = 0 WHERE false", "UPDATE"},
		{"WITH truncate AS (SELECT 1) DELETE FROM orders WHERE false", "DELETE"},
	} {
		insp, _, err := run(e, Request{SQL: tc.sql}, func(context.Context, Inspection) error { return ErrForbidden })
		if !errors.Is(err, ErrForbidden) || insp.StatementType != tc.verb || !insp.Resolved ||
			!slices.Equal(insp.Targets, []string{"sales.main.orders"}) {
			t.Errorf("%q: inspection=%+v err=%v", tc.sql, insp, err)
		}
	}
}

func TestUnicodeWriteInspection(t *testing.T) {
	e := newEngine(t, Options{})
	for _, sql := range []string{
		"CREATE TABLE sales.main.t(preço INT)",
		"INSERT INTO sales.main.t VALUES (0)",
		"CREATE TABLE sales.main.região(id INT)",
	} {
		if _, err := e.db.Exec(sql); err != nil {
			t.Fatalf("%q: %v", sql, err)
		}
	}
	for _, tc := range []struct{ sql, verb, target, verify string }{
		{"UPDATE t SET preço = 1", "UPDATE", "sales.main.t", "SELECT count(*) FROM t WHERE preço = 1"},
		{"INSERT INTO região VALUES (1)", "INSERT", `sales.main."região"`, "SELECT count(*) FROM região WHERE id = 1"},
		{"CREATE TABLE preços(id INT)", "CREATE", "sales.main.preços", "SELECT count(*) + 1 FROM preços"},
	} {
		insp, _, err := run(e, Request{SQL: tc.sql}, func(_ context.Context, i Inspection) error {
			if !i.Resolved || i.StatementType != tc.verb || !slices.Equal(i.Targets, []string{tc.target}) {
				t.Errorf("%q: inspection=%+v", tc.sql, i)
				return ErrForbidden
			}
			return nil
		})
		if err != nil {
			t.Errorf("%q: inspection=%+v err=%v", tc.sql, insp, err)
			continue
		}
		_, rows, err := run(e, Request{SQL: tc.verify}, allowAll)
		if err != nil || len(rows) != 1 || rows[0][0] != int64(1) {
			t.Errorf("%q: rows=%v err=%v", tc.verify, rows, err)
		}
	}
}

func TestReturnsRows(t *testing.T) {
	cases := map[string]bool{
		"SELECT 1":                                           true,
		"  (SELECT 1) UNION (SELECT 2)":                      true,
		"FROM orders":                                        true,
		"SELECT CASE WHEN a THEN 1 END FROM t":               true, // END inside a query
		"WITH x AS (SELECT 1) SELECT * FROM x":               true,
		"WITH x(a) AS (SELECT 1) SELECT * FROM x":            true, // column list, then AS
		"WITH x AS MATERIALIZED (SELECT 1) FROM x":           true,
		"SHOW TABLES":                                        true,
		"DESCRIBE orders":                                    true,
		"EXPLAIN DELETE FROM orders":                         true,
		"PRAGMA version":                                     true,
		"CALL pragma_version()":                              true,
		"INSERT INTO t VALUES (1) RETURNING id":              true,
		"DELETE FROM t RETURNING *":                          true,
		"INSERT INTO t VALUES (1)":                           false,
		"-- note\nUPDATE t SET a = 1":                        false,
		"delete from t where id in (select id from u)":       false,
		"WITH x AS (SELECT 1) INSERT INTO t SELECT * FROM x": false,
		"CREATE TABLE t AS SELECT 1":                         false,
		"COPY t TO 'x.csv'":                                  false,
		"SET threads = 4":                                    false,
		"BEGIN":                                              false,
		"":                                                   true,
	}
	for q, want := range cases {
		if got := ReturnsRows(q); got != want {
			t.Errorf("ReturnsRows(%q) = %v, want %v", q, got, want)
		}
	}
}

func TestTokenizeFailsClosed(t *testing.T) {
	unsafe := []string{
		"SELECT $$ x $$",
		"SELECT $tag$ x $tag$",
		"SELECT /* outer /* inner */ still comment */ 1",
		"SELECT E'it\\'s'",
		"SELECT 'unterminated",
		"SELECT 1 /* unterminated",
		"SELECT -- note\r1",
		"EXPLAIN (ANALYZE\u00a0) SELECT 1",
		"SELECT\u00a01",
		"SELECT \u2003 1",
		"SELECT preço\u200b FROM t",
		"SELECT pre\u200dço FROM t",
		"SELECT \ufeff 1",
		"SELECT\u30001",
		"SELECT preço\u202e FROM t",
		"SELECT preço\u0085 FROM t",
		"SELECT preço☃ FROM t",
		"SELECT \u3164 FROM t",
		"SELECT pre\u115fço FROM t",
		"SELECT preço\u1160 FROM t",
		"SELECT preço\uffa0 FROM t",
		"SELECT preço\u034f FROM t",
		"SELECT preço\ufe0f FROM t",
		"SELECT 1\v",
		"SELECT 1\x7f",
		"SELECT 1 `t`",
		"SELECT '$\x00'",
		"SELECT '\xff'",
		"SELECT preço\xff FROM t",
		"SELECT $",
	}
	for _, q := range unsafe {
		if _, ok := tokenize(q); ok {
			t.Errorf("%q: expected tokenizer to refuse", q)
		}
	}
	safe := []string{
		"SELECT $1, $2",
		"SELECT * FROM t WHERE a = $name",
		"SELECT 'it''s', \"a\"\"b\" -- $$ in a comment",
		"SELECT /* $$ */ 1",
		"SELECT e FROM t WHERE e = 'x'",
		"SELECT price$usd FROM t",
		"SELECT 'café', \"année\" -- café\r\nFROM t",
		"SELECT naïve FROM t",
		"SELECT prec\u0327o٢ FROM região",
		"SELECT\r1",
	}
	for _, q := range safe {
		if _, ok := tokenize(q); !ok {
			t.Errorf("%q: unexpectedly refused", q)
		}
	}
}

func TestUnicodeIdentifiersDoNotFoldToKeywords(t *testing.T) {
	for _, word := range []string{"ſelect", "explaın", "ınſert"} {
		toks, ok := tokenize(word)
		if !ok || len(toks) != 1 || toks[0].kind != tokWord || toks[0].text != word ||
			toks[0].up != "" || toks[0].pos != 0 || toks[0].end != len(word) {
			t.Errorf("%q: tokens=%+v ok=%v", word, toks, ok)
		}
	}
	for _, sql := range []string{"explaın SELECT 1", "EXPLAIN ſelect 1"} {
		if _, _, ok := stripExplain(sql); ok {
			t.Errorf("%q: Unicode identifier accepted as a keyword", sql)
		}
	}
	if _, _, _, ok := writeTargets("ınſert INTO região VALUES (1)"); ok {
		t.Error("Unicode identifier accepted as INSERT")
	}
}

// Regression: a dollar-quoted string made the tokenizer report one INSERT
// target while DuckDB executed another.
func TestParserDifferentialFailsClosed(t *testing.T) {
	e := newEngine(t, Options{})
	exploits := []string{
		"WITH x AS (SELECT $$) INSERT INTO logs.events VALUES (1) -- $$) INSERT INTO crm.clients VALUES (42)",
		"WITH x AS (SELECT /* /* */ ) INSERT INTO logs.events VALUES (1) -- */ 1) INSERT INTO crm.clients VALUES (42)",
	}
	for _, q := range exploits {
		var insp Inspection
		err := e.Query(context.Background(), Request{SQL: q},
			func(_ context.Context, i Inspection) error { insp = i; return ErrForbidden },
			func([]Column, Rows) error { t.Fatal("must not execute"); return nil })
		if err != nil && !errors.Is(err, ErrForbidden) {
			continue // DuckDB rejected it outright: fine
		}
		if insp.Resolved {
			t.Errorf("%q: inspection must be unresolved, got %+v", q, insp)
		}
	}
	_, rows, _ := run(e, Request{SQL: "SELECT count(*) FROM crm.clients"}, nil)
	if rows[0][0] != int64(0) {
		t.Fatalf("crm.clients was written: %v", rows)
	}
}

func TestMergeInspection(t *testing.T) {
	e := newEngine(t, Options{})
	var insp Inspection
	err := e.Query(context.Background(), Request{SQL: "MERGE INTO orders USING (SELECT 1 AS id) s ON orders.id = s.id WHEN MATCHED THEN DELETE"},
		func(_ context.Context, i Inspection) error { insp = i; return ErrForbidden },
		func([]Column, Rows) error { return nil })
	if !errors.Is(err, ErrForbidden) || insp.StatementType != "MERGE" || !insp.Resolved ||
		len(insp.Targets) != 1 || insp.Targets[0] != "sales.main.orders" {
		t.Fatalf("err=%v inspection=%+v", err, insp)
	}
}

func TestUnhandledTypesUnresolved(t *testing.T) {
	e := newEngine(t, Options{})
	for _, q := range []string{"CALL pragma_version()", "VACUUM orders", "ANALYZE orders", "PRAGMA version"} {
		var insp Inspection
		e.Query(context.Background(), Request{SQL: q},
			func(_ context.Context, i Inspection) error { insp = i; return ErrForbidden },
			func([]Column, Rows) error { return nil })
		if insp.StatementType != "" && insp.Resolved {
			t.Errorf("%s: %s must be unresolved", q, insp.StatementType)
		}
	}
	if _, _, err := run(e, Request{SQL: "UPDATE EXTENSIONS"}, nil); !errors.Is(err, ErrForbidden) {
		t.Errorf("UPDATE EXTENSIONS: %v", err)
	}
}

func TestRedactSQL(t *testing.T) {
	cases := map[string]string{
		"SELECT * FROM t WHERE cpf = '123.456.789-00' AND age > 42":                  "SELECT * FROM t WHERE cpf = ? AND age > ?",
		"SELECT \"col 1\", x.y FROM t2 -- secret note\nWHERE v IN (1.5e3, .5, 0x1F)": "SELECT \"col 1\", x.y FROM t2 WHERE v IN (?, ?, ?)",
		"SELECT /* 999 */ a1, $1, $name FROM t":                                      "SELECT a1, $1, $name FROM t",
		"INSERT INTO t VALUES ('it''s', -7)":                                         "INSERT INTO t VALUES (?, -?)",
		"SELECT 'café', \"année\" -- café\r\nFROM t WHERE id = $1":                   "SELECT ?, \"année\" FROM t WHERE id = $1",
		"SELECT preço FROM região WHERE preço > 17":                                  "SELECT preço FROM região WHERE preço > ?",
	}
	for in, want := range cases {
		got, ok := RedactSQL(in)
		if !ok || got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
	for _, sql := range []string{"SELECT $$ secret $$", "SELECT -- note\r'private'", "SELECT\u00a0'private'", "SELECT preço\u200b FROM região"} {
		if redacted, ok := RedactSQL(sql); ok || redacted != "" {
			t.Errorf("%q: got redaction %q, ok=%v, want hash fallback", sql, redacted, ok)
		}
	}
}
