package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/encode"
	"github.com/lucasapassos/curral/internal/engine"
)

// Only bound Flight queries need a typed wire format. In particular a blob,
// timestamp or unsigned integer must not become a JSON string or float.
type clusterFlightStatement struct {
	SQL      string        `json:"sql"`
	Database string        `json:"database"`
	Params   []flightParam `json:"params,omitempty"`
}

func (s *Server) workerDescribe(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	e := workerOf(r.Context())
	ev := e.event
	ev.Event, ev.Database = "prepare", e.query.Database
	s.setSQL(ev, e.query.SQL)
	var d engine.Description
	run := s.runQuery(r.Context(), p, ev, queryCall{
		sql: e.query.SQL, database: e.query.Database, format: "flight",
		describe: func(desc engine.Description) error { d = desc; return nil },
		sink:     resultSink{started: func() bool { return false }},
	})
	if run.err != nil {
		writeError(w, run.status, run.publicError())
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// flightResponse is used only by the in-process dispatcher. The relay feeds
// IPC directly to consume, retaining the slot until the completion proof and
// row count have been verified. Only metadata and errors need a JSON buffer.
type flightResponse struct {
	header  http.Header
	code    int
	body    bytes.Buffer
	result  any
	bytes   int64
	query   queryRequest
	params  []flightParam
	refresh func(context.Context) (*auth.Principal, int)
	consume func(context.Context, io.Reader) (int64, error)
}

func (w *flightResponse) operation() (string, any) {
	if w.query.DryRun {
		return "prepare", clusterFlightStatement{SQL: w.query.SQL, Database: w.query.Database}
	}
	if len(w.params) > 0 {
		return "flight_query", clusterFlightStatement{SQL: w.query.SQL, Database: w.query.Database, Params: w.params}
	}
	return "query", w.query
}

func (w *flightResponse) Header() http.Header  { return w.header }
func (w *flightResponse) WriteHeader(code int) { w.code = code }
func (w *flightResponse) Write(b []byte) (int, error) {
	if w.consume != nil && w.code == http.StatusOK {
		w.bytes += int64(len(b))
		return len(b), nil
	}
	if len(b) > (64<<20)-w.body.Len() {
		return 0, errors.New("worker metadata too large")
	}
	return w.body.Write(b)
}

func (f *flightServer) dispatchFlight(ctx context.Context, p *auth.Principal, op string, filter engine.SchemaFilter, w *flightResponse, dst any) error {
	c := callOf(ctx)
	select {
	case <-f.route.done:
		return status.Error(codes.Unavailable, "gateway unavailable")
	default:
	}
	ctx, cancel := context.WithTimeout(ctx, f.route.timeout)
	defer cancel()
	ctx = context.WithValue(ctx, gatewayArrivalKey{}, time.Now())
	ctx = context.WithValue(ctx, ctxKey{}, c.caller.requestID)
	w.header = make(http.Header)
	w.result = dst
	w.refresh = func(ctx context.Context) (*auth.Principal, int) {
		refreshed, err := f.statementPrincipal(ctx, c)
		if status.Code(err) == codes.Unauthenticated {
			return nil, 401
		}
		if err != nil {
			return nil, 403
		}
		return refreshed, 200
	}
	r := &http.Request{Header: make(http.Header), URL: &url.URL{}, RemoteAddr: c.caller.addr}
	if c.caller.forwardedFor != "" {
		r.Header.Set("X-Forwarded-For", c.caller.forwardedFor)
	}
	if op == "schema" {
		r.URL.RawQuery = url.Values{"database": {filter.Database}, "schema": {filter.Schema}, "table": {filter.Table}}.Encode()
	}
	f.route.gateway.dispatch(op)(w, r.WithContext(ctx), p)
	if code := gatewayContextStatus(ctx); code != 0 {
		return status.Error(grpcCode(code), "gateway request interrupted")
	}
	if w.code != http.StatusOK {
		var failure struct{ Error string }
		if json.Unmarshal(w.body.Bytes(), &failure) != nil || failure.Error == "" {
			failure.Error = "gateway request failed"
		}
		return status.Error(grpcCode(w.code), failure.Error)
	}
	return nil
}

func (f *flightServer) gatewayMetadata(ctx context.Context, op string, filter engine.SchemaFilter) (schemaResponse, error) {
	var result schemaResponse
	if !f.s.requests.begin() {
		return result, status.Error(codes.Unavailable, "server is shutting down")
	}
	defer f.s.requests.end()
	ctx = context.WithValue(ctx, accessConfigKey{}, f.s.currentConfig())
	p, err := f.statementPrincipal(ctx, callOf(ctx))
	if err != nil {
		return result, err
	}
	err = f.dispatchFlight(ctx, p, op, filter, &flightResponse{}, &result)
	return result, err
}

func (f *flightServer) flightDatabases(ctx context.Context, audited bool) ([]engine.DatabaseInfo, error) {
	if f.route != nil {
		result, err := f.gatewayMetadata(ctx, "databases", engine.SchemaFilter{})
		return result.Databases, err
	}
	c := callOf(ctx)
	var ev *audit.Event
	if audited {
		ev = f.s.event(c.caller, "databases", c.p)
	}
	dbs, code, msg := f.s.listDatabases(ctx, c.p, ev)
	if code != http.StatusOK {
		return nil, status.Error(grpcCode(code), msg)
	}
	return dbs, nil
}

func flightQuery(st flightStatement, args []any, prepare bool) *flightResponse {
	return &flightResponse{query: queryRequest{SQL: st.SQL, Database: st.Database, Params: args, Format: string(encode.Arrow), DryRun: prepare}, params: st.Params}
}

// ipc.Reader treats a bare transport EOF as a successful end of stream.
// Require the writer's explicit IPC EOS before checking the HTTP trailers.
type flightMessages struct {
	ipc.MessageReader
	eos bool
}

func (m *flightMessages) Message() (*ipc.Message, error) {
	msg, err := m.MessageReader.Message()
	m.eos = err == io.EOF
	return msg, err
}

func readFlightIPC(ctx context.Context, r io.Reader, start func(*arrow.Schema), send func(context.Context, arrow.RecordBatch) error) (int64, error) {
	opts := []ipc.Option{ipc.WithMetadataSizeLimit(16 << 20), ipc.WithBodySizeLimit(256 << 20)}
	messages := &flightMessages{MessageReader: ipc.NewMessageReader(r, opts...)}
	rr, err := ipc.NewReaderFromMessageReader(messages, opts...)
	if err != nil {
		return 0, err
	}
	defer rr.Release()
	start(rr.Schema())
	var rows int64
	for rr.Next() {
		rec := rr.RecordBatch()
		if err := send(ctx, rec); err != nil {
			return rows, err
		}
		rows += rec.NumRows()
	}
	if err := rr.Err(); err != nil {
		return rows, err
	}
	if !messages.eos {
		return rows, io.ErrUnexpectedEOF
	}
	return rows, nil
}
