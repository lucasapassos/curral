package engine

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	duckdb "github.com/duckdb/duckdb-go/v2"

	"github.com/lucasapassos/curral/internal/audit"
)

const (
	auditCatalog = "curral"
	auditSchema  = "system"
	historyTable = "curral.system.query_history"
	runningTable = "curral.system.running_queries"
	historyScan  = "curral_internal_query_history_scan"
	runningScan  = "curral_internal_running_queries_scan"
)

var errHistoryRead = errors.New("could not read audit history")

func (e *Engine) bootAuditTables(ctx context.Context, conn *sql.Conn) error {
	if !e.auditTablesEnabled() {
		return nil
	}
	if _, err := conn.ExecContext(ctx, "ATTACH ':memory:' AS curral; CREATE SCHEMA curral.system"); err != nil {
		return fmt.Errorf("creating reserved audit catalog: %w", err)
	}

	types := map[string]string{}
	for _, col := range audit.ParquetColumns() {
		types[col.Name] = col.Type
	}
	schema, err := json.Marshal(types)
	if err != nil {
		return err
	}
	colType, err := duckdb.NewTypeInfo(duckdb.TYPE_VARCHAR)
	if err != nil {
		return err
	}
	column := []duckdb.ColumnInfo{{Name: "record_json", T: colType}}
	register := func(table, name string) error {
		// Require the internal view's argument even for dynamically built SQL.
		key := rand.Text()
		f := duckdb.RowTableFunction{
			Config: duckdb.TableFunctionConfig{Arguments: []duckdb.TypeInfo{colType}},
			BindArgumentsContext: func(ctx context.Context, _ map[string]any, args ...any) (duckdb.RowTableSource, error) {
				if args[0] != key {
					return nil, ErrForbidden
				}
				scope, _ := ctx.Value(auditExecutionKey{}).(*auditExecution)
				if scope != nil && !scope.tables[table] {
					scope = nil
				}
				return &auditTableSource{engine: e, table: table, column: column, scope: scope}, nil
			},
		}
		if err := duckdb.RegisterTableUDF(conn, name, f); err != nil {
			return err
		}
		duration := "CAST(json_extract(timing_ms, '$.total') AS DOUBLE)"
		if table == runningTable {
			duration = "greatest(0, date_diff('millisecond', ts, current_timestamp))"
		}
		_, err := conn.ExecContext(ctx, "CREATE VIEW "+table+" AS SELECT records.*, "+duration+" AS duration_ms"+
			" FROM (SELECT unnest(json_transform(record_json, "+quoteString(string(schema))+")) FROM "+name+"("+quoteString(key)+")) records")
		return err
	}

	if e.opts.AuditHistory != nil {
		e.auditDB, err = audit.OpenParquetDB(ctx, *e.opts.AuditHistory)
		if err != nil {
			return err
		}
		// A join can hold one batch cursor open while it starts another scan.
		e.auditDB.SetMaxOpenConns(0)
		if err := register(historyTable, historyScan); err != nil {
			return err
		}
	}
	if e.opts.Running != nil {
		return register(runningTable, runningScan)
	}
	return nil
}

func (e *Engine) auditTablesEnabled() bool {
	return e.opts.AuditHistory != nil || e.opts.Running != nil
}

func internalAuditTable(function string) string {
	switch function {
	case historyScan:
		return historyTable
	case runningScan:
		return runningTable
	default:
		return ""
	}
}

type auditExecutionKey struct{}

// auditExecution is attached only to an authorized request's execution context.
// Cursors are also closed on early exit (LIMIT, cancellation or an emitter error).
type auditExecution struct {
	ctx    context.Context
	tables map[string]bool
	mu     sync.Mutex
	reads  []*auditTableSource

	runningOnce sync.Once
	running     []audit.Event
	historyOnce sync.Once
	files       []string
	historyErr  error
}

func newAuditExecution(ctx context.Context, insp Inspection) *auditExecution {
	if !insp.Resolved || insp.StatementType != "SELECT" {
		return nil
	}
	var scope *auditExecution
	for _, table := range insp.Tables {
		if table != historyTable && table != runningTable {
			continue
		}
		if scope == nil {
			scope = &auditExecution{ctx: ctx, tables: map[string]bool{}}
		}
		scope.tables[table] = true
	}
	return scope
}

func (s *auditExecution) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, read := range s.reads {
		if read.rows != nil {
			_ = read.rows.Close()
		}
	}
}

func auditCatalogWrite(query, database string, insp Inspection) bool {
	switch insp.StatementType {
	case "SELECT", "EXPLAIN":
		return false
	}
	if strings.EqualFold(database, auditCatalog) {
		return true
	}
	for _, table := range append(append([]string(nil), insp.Tables...), insp.Targets...) {
		if strings.HasPrefix(strings.ToLower(table), auditCatalog+".") {
			return true
		}
	}
	// Writes such as CREATE/DROP SCHEMA may not yield a qualified target.
	tokens, ok := tokenize(query)
	if !ok {
		return true
	}
	for _, tok := range tokens {
		if (tok.kind == tokWord || tok.kind == tokQuoted) && strings.EqualFold(tok.text, auditCatalog) {
			return true
		}
	}
	return false
}

type auditTableSource struct {
	engine *Engine
	table  string
	column []duckdb.ColumnInfo
	scope  *auditExecution

	running []audit.Event
	rows    *sql.Rows
	files   []string
	started bool
}

func (s *auditTableSource) ColumnInfos() []duckdb.ColumnInfo     { return s.column }
func (s *auditTableSource) Cardinality() *duckdb.CardinalityInfo { return nil }
func (s *auditTableSource) Init()                                {}

func (s *auditTableSource) FillRow(row duckdb.Row) (bool, error) {
	if s.scope == nil {
		return false, nil
	}
	if !s.started {
		s.started = true
		if s.table == runningTable {
			s.scope.runningOnce.Do(func() { s.scope.running = s.engine.opts.Running() })
			s.running = s.scope.running
		} else {
			s.scope.mu.Lock()
			s.scope.reads = append(s.scope.reads, s)
			s.scope.mu.Unlock()
			s.scope.historyOnce.Do(func() {
				s.scope.files, s.scope.historyErr = s.engine.historyFiles(s.scope.ctx)
			})
			if s.scope.historyErr != nil {
				return false, s.scope.historyErr
			}
			s.files = s.scope.files
		}
	}

	var record string
	if s.table == runningTable {
		if len(s.running) == 0 {
			return false, nil
		}
		ev := s.running[0]
		s.running = s.running[1:]
		b, err := json.Marshal(ev)
		if err != nil {
			return false, err
		}
		record = string(b)
	} else {
		var err error
		record, err = s.nextHistory()
		if err != nil || record == "" {
			return false, err
		}
	}
	return true, row.SetRowValue(0, record)
}

func (e *Engine) historyFiles(ctx context.Context) ([]string, error) {
	pattern := strings.TrimRight(e.opts.AuditHistory.Path, "/") + "/audit-*.parquet"
	rows, err := e.auditDB.QueryContext(ctx, "SELECT file FROM glob(?) ORDER BY file", pattern)
	if err != nil {
		return nil, errHistoryRead
	}
	defer rows.Close()
	var files []string
	for rows.Next() {
		var file string
		if err := rows.Scan(&file); err != nil {
			return nil, errHistoryRead
		}
		files = append(files, file)
	}
	if rows.Err() != nil {
		return nil, errHistoryRead
	}
	return files, nil
}

func (s *auditTableSource) nextHistory() (string, error) {
	for {
		if s.rows != nil {
			if s.rows.Next() {
				var record string
				if err := s.rows.Scan(&record); err != nil {
					return "", errHistoryRead
				}
				return record, nil
			}
			err := s.rows.Err()
			_ = s.rows.Close()
			s.rows = nil
			if err != nil {
				return "", errHistoryRead
			}
		}
		if len(s.files) == 0 {
			return "", nil
		}
		file := s.files[0]
		s.files = s.files[1:]
		rows, err := s.engine.auditDB.QueryContext(s.scope.ctx,
			"SELECT to_json(t)::VARCHAR FROM read_parquet(?) t WHERE event = 'query'", file)
		if err != nil {
			return "", errHistoryRead
		}
		s.rows = rows
	}
}
