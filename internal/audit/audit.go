// Package audit writes one JSON line per request decision to a dedicated
// local sink, separate from operational logs, and optionally exports batches.
//
// Writes are asynchronous so disk latency stays off the query path. Queries
// with a local sink fail closed: before anything executes the server reserves a slot, which
// fails while the sink is unhealthy or the queue is full, so no query runs
// without room to record it. Events for requests that execute nothing
// (denials, auth failures) are best-effort.
package audit

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Event is one audit record. Fields are stable: consumers parse them.
type Event struct {
	TS                time.Time           `json:"ts"`
	Event             string              `json:"event"` // query, schema, auth_failure, doc_create, doc_update, doc_delete, ...
	RequestID         string              `json:"request_id"`
	Actor             string              `json:"actor,omitempty"`
	Identity          any                 `json:"identity,omitempty"`
	Caller            any                 `json:"caller,omitempty"`
	Agent             string              `json:"agent,omitempty"`
	RunID             string              `json:"run_id,omitempty"`
	ParentRunID       string              `json:"parent_run_id,omitempty"`
	User              string              `json:"user"`
	AuthMethod        string              `json:"auth_method,omitempty"` // basic, api_key, jwt
	Roles             []string            `json:"roles,omitempty"`
	RemoteAddr        string              `json:"remote_addr"`
	ForwardedFor      string              `json:"forwarded_for,omitempty"`
	Database          string              `json:"database,omitempty"`
	StatementType     string              `json:"statement_type,omitempty"`
	SQL               string              `json:"sql,omitempty"`
	SQLSHA256         string              `json:"sql_sha256,omitempty"`
	ParamsCount       int                 `json:"params_count"`
	Doc               string              `json:"doc,omitempty"` // semantic document id (doc_* events)
	Tables            []string            `json:"tables,omitempty"`
	Targets           []string            `json:"targets,omitempty"`
	Functions         []string            `json:"functions,omitempty"`
	HiddenRemoteScans int                 `json:"hidden_remote_scans,omitempty"` // lake scans behind views/macros
	Resolved          *bool               `json:"resolved,omitempty"`
	Decision          string              `json:"decision"`   // allow, deny, error
	DecidedBy         string              `json:"decided_by"` // policy, engine, auth, queue, audit, request
	Limits            map[string]any      `json:"limits,omitempty"`
	RowFilters        []string            `json:"row_filters,omitempty"`    // tables read through an RLS filter
	MaskedColumns     map[string][]string `json:"masked_columns,omitempty"` // table -> masked columns
	PolicySHA256      string              `json:"policy_sha256,omitempty"`
	Status            int                 `json:"status"`
	Rows              int64               `json:"rows"`
	Bytes             int64               `json:"bytes"`
	TimingMS          map[string]float64  `json:"timing_ms,omitempty"`
	Error             string              `json:"error,omitempty"`
	Version           string              `json:"curral_version"`
}

var (
	ErrUnavailable = errors.New("audit log unavailable")
	ErrQueueFull   = errors.New("audit queue full")
)

// Writer serializes events to the sink in the background.
type Writer struct {
	path    string // "-" for stdout; read under mu
	name    string // path at Open, for logs
	log     *slog.Logger
	ch      chan []byte
	slots   chan struct{} // one per event queued or reserved
	done    chan struct{}
	closing sync.Once
	inputMu sync.RWMutex // guards closing the queue against writers
	closed  atomic.Bool
	local   atomic.Bool

	configMu  sync.Mutex // serializes output replacement and shutdown
	exportsMu sync.RWMutex
	exports   []*exportWorker
	retired   sync.WaitGroup

	mu   sync.Mutex // guards f and bw
	f    *os.File
	bw   *bufio.Writer
	fail atomic.Pointer[error]

	Written, Dropped atomic.Int64
	// Export totals are per destination. ExportErrors counts failed attempts.
	ExportWritten, ExportDropped, ExportErrors atomic.Int64
}

// Open starts a writer for path ("-" = stdout) with room for queue events.
func Open(path string, queue int, log *slog.Logger) (*Writer, error) {
	return OpenWithSinks(path, queue, log, nil)
}

// OpenWithSinks starts a writer. An empty local path enables best-effort
// export only, with no reservation failures caused by export congestion.
func OpenWithSinks(path string, queue int, log *slog.Logger, sinks []SinkConfig) (*Writer, error) {
	if queue < 1 {
		queue = 1
	}
	workers, err := prepareWorkers(queue, sinks)
	if err != nil {
		return nil, err
	}
	w := &Writer{
		path:  path,
		name:  path,
		log:   log,
		ch:    make(chan []byte, queue),
		slots: make(chan struct{}, queue),
		done:  make(chan struct{}),
	}
	if err := w.open(); err != nil {
		return nil, err
	}
	w.exports = workers
	w.startWorkers(workers, sinks)
	go w.loop()
	go w.recover()
	return w, nil
}

func (w *Writer) open() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.openPath(w.path)
}

// openPath replaces the current local output after the new one is opened.
func (w *Writer) openPath(path string) error {
	var file *os.File
	var out io.Writer
	switch path {
	case "-":
		out = os.Stdout
	case "":
	default:
		var err error
		file, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		out = file
	}
	if w.bw != nil {
		if err := w.bw.Flush(); err != nil && w.Healthy() == nil {
			if file != nil {
				file.Close()
			}
			w.setFail(err)
			return err
		}
	}
	if w.f != nil {
		w.f.Close()
	}
	w.path = path
	w.f = file
	w.bw = nil
	if out != nil {
		w.bw = bufio.NewWriterSize(out, 64<<10)
	}
	w.local.Store(w.bw != nil)
	return nil
}

// ReplaceOutputs updates the destinations. Retired workers drain in the
// background while new events flow to the replacement sinks.
func (w *Writer) ReplaceOutputs(path string, sinks []SinkConfig) error {
	w.configMu.Lock()
	defer w.configMu.Unlock()
	if w.closed.Load() {
		return ErrUnavailable
	}
	workers, err := prepareWorkers(cap(w.ch), sinks)
	if err != nil {
		return err
	}
	w.mu.Lock()
	if path != w.path {
		err = w.openPath(path)
		if err == nil {
			w.fail.Store(nil)
		}
	}
	w.mu.Unlock()
	if err != nil {
		return err
	}
	w.startWorkers(workers, sinks)
	w.exportsMu.Lock()
	old := w.exports
	w.exports = workers
	w.exportsMu.Unlock()
	if len(old) > 0 {
		w.retired.Go(func() { retireWorkers(old) })
	}
	return nil
}

// Reopen reopens the sink (e.g. after logrotate moved the file) and proves
// it writable by recording an audit_reopened event; only then is a previous
// failure cleared.
func (w *Writer) Reopen() error { return w.reopenAndProbe("audit_reopened") }

func (w *Writer) setPath(p string) {
	w.mu.Lock()
	w.path = p
	w.mu.Unlock()
}

func (w *Writer) reopenAndProbe(event string) error {
	w.configMu.Lock()
	defer w.configMu.Unlock()
	if w.closed.Load() {
		return ErrUnavailable
	}
	if err := w.open(); err != nil {
		w.setFail(err)
		return err
	}
	line, _ := json.Marshal(&Event{TS: time.Now().UTC(), Event: event})
	w.mu.Lock()
	line = append(line, '\n')
	var err error
	if w.bw != nil {
		_, err = w.bw.Write(line)
		if err == nil {
			err = w.bw.Flush()
		}
	}
	w.mu.Unlock()
	if err != nil {
		w.setFail(err)
		return err
	}
	w.fanOut(line)
	if w.fail.Swap(nil) != nil {
		w.log.Info("audit log recovered", "path", w.name)
	}
	return nil
}

// Healthy returns the last write error, if the sink is failing.
func (w *Writer) Healthy() error {
	if p := w.fail.Load(); p != nil {
		return *p
	}
	return nil
}

func (w *Writer) setFail(err error) {
	if w.fail.Swap(&err) == nil {
		w.log.Error("audit log write failed; queries are rejected until it recovers", "path", w.name, "err", err)
	}
}

// Reservation is a queue slot held for one event.
type Reservation struct {
	w      *Writer
	queued bool
	used   atomic.Bool
}

// Reserve claims room for one event, waiting up to wait for a free slot.
// It fails while the sink is unhealthy.
func (w *Writer) Reserve(wait time.Duration) (*Reservation, error) {
	if w.closed.Load() {
		return nil, ErrUnavailable
	}
	if !w.local.Load() {
		return &Reservation{w: w}, nil
	}
	if err := w.Healthy(); err != nil {
		return nil, ErrUnavailable
	}
	select {
	case w.slots <- struct{}{}:
		return &Reservation{w: w, queued: true}, nil
	default:
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case w.slots <- struct{}{}:
		return &Reservation{w: w, queued: true}, nil
	case <-t.C:
		return nil, ErrQueueFull
	}
}

// Write queues ev using the reservation. It never blocks.
func (r *Reservation) Write(ev *Event) {
	if !r.used.CompareAndSwap(false, true) {
		return
	}

	w := r.w
	if !r.queued && ev.Error != "" {
		safe := *ev
		safe.Error = ""
		ev = &safe
	}
	b, err := json.Marshal(ev)
	if err != nil {
		if r.queued {
			<-w.slots
		}
		w.log.Error("audit event marshal failed")
		return
	}
	line := append(b, '\n')
	exportLine := line
	if ev.Error != "" {
		exportLine = nil
		if w.hasExports() {
			safe := *ev
			safe.Error = ""
			if data, err := json.Marshal(&safe); err == nil {
				exportLine = append(data, '\n')
			}
		}
	}
	w.inputMu.RLock()
	defer w.inputMu.RUnlock()
	if w.closed.Load() {
		if r.queued {
			<-w.slots
		}
		return
	}
	if exportLine != nil {
		w.fanOut(exportLine)
	}
	if r.queued {
		w.ch <- line // a slot is held, so ch has room
	}
}

// Release frees an unused reservation.
func (r *Reservation) Release() {
	if r.used.CompareAndSwap(false, true) && r.queued {
		<-r.w.slots
	}
}

// Record writes ev if there is room right now; otherwise it is dropped and
// counted. For events whose request executed nothing.
func (w *Writer) Record(ev *Event) {
	r, err := w.Reserve(0)
	if err != nil {
		w.Dropped.Add(1)
		w.log.Warn("audit event dropped", "event", ev.Event, "request_id", ev.RequestID, "err", err)
		return
	}
	r.Write(ev)
}

func (w *Writer) loop() {
	defer close(w.done)
	for b := range w.ch {
		w.mu.Lock()
		var err error
		if w.bw != nil {
			_, err = w.bw.Write(b)
			if err == nil && len(w.ch) == 0 {
				err = w.bw.Flush() // batch: flush once the queue drains
			}
		}
		w.mu.Unlock()
		<-w.slots
		if err != nil {
			w.Dropped.Add(1)
			w.setFail(err)
			continue
		}
		w.Written.Add(1)
	}
	w.mu.Lock()
	if w.bw != nil {
		if err := w.bw.Flush(); err != nil {
			w.setFail(err)
		}
	}
	if w.f != nil {
		w.f.Close()
	}
	w.mu.Unlock()
}

// recover periodically retries a failing sink.
func (w *Writer) recover() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-t.C:
			if w.Healthy() != nil {
				w.reopenAndProbe("audit_recovered")
			}
		}
	}
}

// Close drains the queue and closes the sink.
func (w *Writer) Close() error {
	w.closing.Do(func() {
		w.configMu.Lock()
		w.inputMu.Lock()
		w.closed.Store(true)
		close(w.ch)
		w.inputMu.Unlock()
		w.exportsMu.Lock()
		workers := w.exports
		w.exports = nil
		w.exportsMu.Unlock()
		w.configMu.Unlock()
		retireWorkers(workers)
		w.retired.Wait()
	})
	<-w.done
	return w.Healthy()
}
