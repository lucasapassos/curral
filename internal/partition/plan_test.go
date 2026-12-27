package partition

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/engine"
)

const planConfig = `{"jobs":[{"name":"orders","database":"db","schema":"main","table":"orders","key":"id","value":"amount","cuts":[0,100],"parallelism":2}]}`

func planJob(t *testing.T) Job {
	t.Helper()
	jobs, err := Parse([]byte(planConfig))
	if err != nil {
		t.Fatal(err)
	}
	return jobs["orders"]
}

func TestPlanParse(t *testing.T) {
	j := planJob(t)
	if j.Parallelism != 2 || !slices.Equal(j.Cuts, []int64{0, 100}) {
		t.Fatal(j)
	}
	entry := strings.TrimSuffix(strings.TrimPrefix(planConfig, `{"jobs":[`), `]}`)
	entries := make([]string, 65)
	for i := range entries {
		entries[i] = strings.Replace(entry, "orders", fmt.Sprintf("orders%d", i), 1)
	}
	if jobs, err := Parse([]byte(`{"jobs":[` + strings.Join(entries[:64], ",") + `]}`)); err != nil || len(jobs) != 64 {
		t.Fatalf("64 jobs: count=%d err=%v", len(jobs), err)
	}
	for _, bad := range []string{
		`{"jobs":[` + strings.Join(entries, ",") + `]}`,
		"null", `{"jobs":[]}`, `{"jobs":[null]}`, planConfig + "{}", planConfig + strings.Repeat(" ", MaxConfigBytes),
		`{"jobs":[` + entry + "," + entry + `]}`, `{"jobs":[` + entry + `],"jobs":[]}`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted %.160s", bad)
		}
	}
	for _, pair := range [][2]string{
		{`"jobs"`, `"Jobs"`}, {`"name"`, `"unknown":true,"name"`}, {`"name"`, `"na\u006de":"x","name"`},
		{`"db"`, `null`}, {`"main"`, `"a.b"`}, {`"table":"orders"`, `"table":"x\";--"`},
		{`"id"`, `"1id"`}, {`"amount"`, `"` + strings.Repeat("x", 65) + `"`},
		{`[0,100]`, `[]`}, {`[0,100]`, `[null,100]`}, {`[0,100]`, `[0,0]`}, {`[0,100]`, `[2,1]`},
		{`[0,100]`, `[1.5]`}, {`[0,100]`, `[9223372036854775808]`}, {`"parallelism":2`, `"parallelism":0`}, {`"parallelism":2`, `"parallelism":4`},
	} {
		bad := strings.Replace(planConfig, pair[0], pair[1], 1)
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestPlanBounds(t *testing.T) {
	j := planJob(t)
	for _, index := range []int{-1, 3} {
		if _, err := j.SQL(index); err == nil {
			t.Errorf("accepted index %d", index)
		}
	}
	j.Cuts = make([]int64, 31)
	for i := range j.Cuts {
		j.Cuts[i] = int64(i)
	}
	j.Parallelism = 8
	j.Table = "select"
	if q, err := j.SQL(31); err != nil || !strings.Contains(q, `"db"."main"."select"`) {
		t.Fatal(q, err)
	}
	for _, change := range []func(*Job){
		func(j *Job) { j.Cuts = append(j.Cuts, 31) }, func(j *Job) { j.Parallelism = 9 }, func(j *Job) { j.Key = `bad"key` },
	} {
		bad := j
		change(&bad)
		if _, err := bad.SQL(0); err == nil || bad.ReferenceSQL() != "" {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestPlanDuckDBTypes(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	j := planJob(t)
	j.Database = "memory"
	for _, typ := range []string{"TINYINT", "SMALLINT", "INTEGER", "BIGINT", "HUGEINT", "UBIGINT", "DECIMAL(10,2)", "DOUBLE", "VARCHAR", "BOOLEAN"} {
		for _, columns := range []string{"id " + typ + ", amount BIGINT", "id BIGINT, amount " + typ} {
			if _, err := db.Exec("CREATE OR REPLACE TABLE orders (" + columns + ")"); err != nil {
				t.Fatal(err)
			}
			q, err := j.SQL(1)
			if err != nil {
				t.Fatal(err)
			}
			var rows, values, fragment string
			var total sql.NullString
			err = db.QueryRow(q).Scan(&rows, &values, &total, &fragment)
			if slices.Contains([]string{"TINYINT", "SMALLINT", "INTEGER", "BIGINT"}, typ) {
				if err != nil || rows != "0" || values != "0" || total.Valid || fragment != "1" {
					t.Fatalf("%s: %v %v %v %v %v", columns, err, rows, values, total, fragment)
				}
			} else if err == nil {
				t.Errorf("accepted %s on empty input", columns)
			}
		}
	}
}

func TestPlanReadOnlyProtection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.duckdb")
	db, err := sql.Open("duckdb", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE orders(id BIGINT,amount BIGINT);
 INSERT INTO orders VALUES (NULL,5),(-9223372036854775808,-2),(-1,9),(0,NULL),(99,NULL),
 (100,9223372036854775807),(9223372036854775807,9223372036854775807)`)
	closeErr := db.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	cat := &config.Catalog{Default: "db", Databases: []config.Database{{Name: "db", Path: path, Options: map[string]any{"READ_ONLY": true}}}}
	e, err := engine.Open(t.Context(), cat, engine.Options{MaxConcurrency: 1}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	j := planJob(t)
	j.Cuts = []int64{math.MinInt64, 0, 100, 101, math.MaxInt64}
	var protection map[string]engine.Protection
	check := func(q string, want ...driver.Value) {
		t.Helper()
		authorized, emitted := false, false
		err := e.Query(t.Context(), engine.Request{SQL: q, Database: "db", ReadOnly: true, Protect: &protection},
			func(_ context.Context, in engine.Inspection) error {
				if !in.Resolved || !slices.Equal(in.Tables, []string{"db.main.orders"}) {
					return fmt.Errorf("unexpected inspection %+v", in)
				}
				authorized = true
				return nil
			}, func(cols []engine.Column, rs engine.Rows) error {
				emitted = true
				names := []string{"rows_count", "values_count", "total", "fragment"}
				if len(cols) != len(want) {
					return fmt.Errorf("unexpected columns %v", cols)
				}
				for i, c := range cols {
					if c.Name != names[i] || c.Type != "VARCHAR" {
						return fmt.Errorf("unexpected column %v", c)
					}
				}
				row := make([]driver.Value, len(cols))
				if err := rs.Next(row); err != nil {
					return err
				}
				if !slices.Equal(row, want) {
					return fmt.Errorf("got %v want %v", row, want)
				}
				if err := rs.Next(row); err != io.EOF {
					return fmt.Errorf("expected EOF, got %v", err)
				}
				return nil
			})
		if err != nil || !authorized || !emitted {
			t.Fatalf("%s: %v authorized=%t emitted=%t", q, err, authorized, emitted)
		}
	}
	check(j.ReferenceSQL(), "7", "5", "18446744073709551626")
	wide := j
	wide.Cuts = []int64{100}
	last, err := wide.SQL(1)
	if err != nil {
		t.Fatal(err)
	}
	check(last, "2", "2", "18446744073709551614", "1")
	for i, want := range [][]driver.Value{
		{"1", "1", "5", "0"}, {"2", "2", "7", "1"}, {"2", "0", nil, "2"},
		{"1", "1", "9223372036854775807", "3"}, {"0", "0", nil, "4"}, {"1", "1", "9223372036854775807", "5"},
	} {
		q, err := j.SQL(i)
		if err != nil {
			t.Fatal(err)
		}
		check(q, want...)
	}
	protection = map[string]engine.Protection{"db.main.orders": {Filter: "id >= 100", Masks: map[string]string{"id": "0", "amount": "-3"}}}
	check(j.ReferenceSQL(), "2", "2", "-6")
	for i := 0; i <= len(j.Cuts); i++ {
		q, err := j.SQL(i)
		if err != nil {
			t.Fatal(err)
		}
		if i == 2 {
			check(q, "2", "2", "-6", "2")
		} else {
			check(q, "0", "0", nil, fmt.Sprint(i))
		}
	}
}
