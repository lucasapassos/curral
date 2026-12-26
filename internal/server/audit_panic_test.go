package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/engine"
)

// A panic while a result is delivered is recorded, and does not keep the
// audit slot: more of them than the queue has room for leave it usable.
func TestPanicRecordsAuditEventAndFreesSlot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	_, aw := newServerWithAudit(t, path)
	s := lastServer
	p := &auth.Principal{Name: "admin", Roles: []string{"admin"}, Method: auth.MethodBasic}
	const runs = 70 // the test queue holds 64 events
	for i := range runs {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("run %d did not panic", i)
				}
			}()
			s.runQuery(context.Background(), p, s.event(caller{}, "query", p), queryCall{
				sql: "SELECT 1", format: "json",
				sink: resultSink{
					rows: func(engine.Inspection, int64, []engine.Column, engine.Rows) (int64, int64, error) {
						panic("sink failure")
					},
					started: func() bool { return false },
				},
			})
		}()
	}
	aw.Close()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), "internal error before the request finished"); n != runs {
		t.Fatalf("%d events recorded, want %d", n, runs)
	}
}
