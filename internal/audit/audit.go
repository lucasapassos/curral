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
	"bytes"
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
	WorkerID          string              `json:"worker_id,omitempty"`
	WorkerInstance    string              `json:"worker_instance,omitempty"`
	WorkloadClass     string              `json:"workload_class,omitempty"`
	ClusterRevision   string              `json:"cluster_revision,omitempty"`
	JobID             string              `json:"job_id,omitempty"`
	JobName           string              `json:"job_name,omitempty"`
	Partition         int                 `json:"partition,omitempty"`
	Partitions        int                 `json:"partitions,omitempty"`
	Actor             string              `json:"actor,omitempty"`
	Identity          any                 `json:"identity,omitempty"`
	Caller            any                 `json:"caller,omitempty"`
	Agent             string              `json:"agent,omitempty"`
	RunID             string              `json:"run_id,omitempty"`
	ParentRunID       string              `json:"parent_run_id,omitempty"`
	User              string              `json:"user"`
	AuthMethod        string              `json:"auth_method,omitempty"` // basic, api_key, jwt
	Issuer            string              `json:"issuer,omitempty"`      // verified OIDC issuer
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
	Suppressed        int64               `json:"suppressed,omitempty"`
	Truncated         bool                `json:"truncated,omitempty"`
}

var (
	ErrUnavailable = errors.New("audit log unavailable")
	ErrQueueFull   = errors.New("audit queue full")
)

// Writer serializes events to the sink in the background.
type Writer struct {
	path     string // "-" for stdout; read under mu
	name     string // path at Open, for logs
	log      *slog.Logger
	ch       chan queuedEvent
	slots    chan struct{} // one per reserved, queued or unflushed event
	wake     chan struct{}
	stop     chan struct{}
	done     chan struct{}
	closing  sync.Once
	stopping atomic.Bool
	local    bool

	configMu  sync.Mutex // serializes output replacement and shutdown
	exportsMu sync.RWMutex
	exports   []*exportWorker
	retired   sync.WaitGroup

	enqueueMu sync.Mutex // serializes enqueue with the recovery health transition
	mu        sync.Mutex // guards the sink and pending batch
	f         *os.File
	out       io.Writer
	regular   bool
	closed    bool
	pending   batch

	fail            atomic.Pointer[error]
	bestEffortBytes atomic.Int64

	Written, Dropped atomic.Int64
	// Export totals are per destination. ExportErrors counts failed attempts.
	ExportWritten, ExportDropped, ExportErrors atomic.Int64
}

type batch struct {
	data       []byte
	offset     int // bytes accepted by out if the last attempt failed
	count      int
	bestEffort int64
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
		local: path != "",
		name:  path,
		log:   log,
		ch:    make(chan queuedEvent, queue),
		slots: make(chan struct{}, queue),
		wake:  make(chan struct{}, 1),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	if w.local {
		if err := w.openLocked(); err != nil {
			return nil, err
		}
	}
	w.exports = workers
	w.startWorkers(workers, sinks)
	go w.loop()
	go w.recover()
	return w, nil
}

// ReplaceOutputs updates the destinations. Retired workers drain in the
// background while new events flow to the replacement sinks.
func (w *Writer) ReplaceOutputs(path string, sinks []SinkConfig) error {
	w.configMu.Lock()
	defer w.configMu.Unlock()
	if w.stopping.Load() {
		return ErrUnavailable
	}
	workers, err := prepareWorkers(cap(w.ch), sinks)
	if err != nil {
		return err
	}
	w.mu.Lock()
	if (path == "") != (w.path == "") {
		err = errors.New("changing local audit availability requires restart")
	} else if path != w.path {
		old := w.path
		w.path = path
		if err = w.reopenLocked("audit_reopened"); err != nil {
			w.path = old
			w.setFail(err)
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

func (w *Writer) openLocked() error {
	var f *os.File
	var regular bool
	if w.path != "-" {
		var err error
		f, err = os.OpenFile(w.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		info, err := f.Stat()
		if err != nil {
			f.Close()
			return err
		}
		regular = info.Mode().IsRegular()
	}
	if w.f != nil {
		w.f.Close()
	}
	w.f, w.regular = f, regular
	w.out = os.Stdout
	if f != nil {
		w.out = f
	}
	return nil
}

// Reopen reopens the sink (e.g. after logrotate moved the file). A failing
// writer becomes healthy once the reopened sink accepts its pending events
// and the reopen marker.
func (w *Writer) Reopen() error { return w.reopenAndProbe("audit_reopened") }

func (w *Writer) setPath(p string) {
	w.mu.Lock()
	w.path = p
	w.mu.Unlock()
}

func (w *Writer) reopenAndProbe(event string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return ErrUnavailable
	}
	if !w.local {
		return nil
	}
	err := w.reopenLocked(event)
	if err != nil {
		w.setFail(err)
	}
	return err
}

func (w *Writer) reopenLocked(event string) error {
	if err := w.repairLocked(); err != nil {
		return err
	}
	if err := w.openLocked(); err != nil {
		return err
	}
	if err := w.flushLocked(); err != nil {
		return err
	}
	line, _ := json.Marshal(&Event{TS: time.Now().UTC(), Event: event})
	w.pending.data = append(line, '\n')
	if err := w.flushLocked(); err != nil {
		return err
	}
	if w.Healthy() == nil {
		return nil
	}
	for {
		w.enqueueMu.Lock()
		if len(w.ch) == 0 {
			w.fail.Store(nil)
			w.enqueueMu.Unlock()
			w.log.Info("audit log recovered", "path", w.name)
			return nil
		}
		w.enqueueMu.Unlock()
		w.takeBatchLocked()
		if err := w.flushLocked(); err != nil {
			return err
		}
	}
}

// Remove a partial line from the failed file before switching destinations.
// Complete lines can remain in the old file. Retrying the batch may duplicate
// those records. Streams cannot be truncated, so finish the write in place.
func (w *Writer) repairLocked() error {
	if w.pending.offset == 0 {
		return nil
	}
	if !w.regular {
		return w.flushLocked()
	}
	written := w.pending.data[:w.pending.offset]
	if tail := len(written) - bytes.LastIndexByte(written, '\n') - 1; tail > 0 {
		end, err := w.f.Seek(0, io.SeekCurrent)
		if err != nil {
			return err
		}
		info, err := w.f.Stat()
		if err != nil {
			return err
		}
		if end != info.Size() || end < int64(tail) {
			return errors.New("audit file changed during a partial write")
		}
		if err := w.f.Truncate(end - int64(tail)); err != nil {
			return err
		}
	}
	w.pending.offset = 0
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
	if w.Healthy() != nil {
		return nil, ErrUnavailable
	}
	select {
	case <-w.stop:
		return nil, ErrUnavailable
	default:
	}
	if !w.local {
		return &Reservation{w: w}, nil
	}
	select {
	case w.slots <- struct{}{}:
		return w.newReservation()
	default:
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case w.slots <- struct{}{}:
		return w.newReservation()
	case <-w.stop:
		return nil, ErrUnavailable
	case <-t.C:
		return nil, ErrQueueFull
	}
}

func (w *Writer) newReservation() (*Reservation, error) {
	if w.Healthy() != nil {
		<-w.slots
		return nil, ErrUnavailable
	}
	return &Reservation{w: w, queued: true}, nil
}

// Write queues ev using the reservation. It never blocks.
func (r *Reservation) Write(ev *Event) {
	r.write(ev, false)
}

type queuedEvent struct {
	line       []byte
	bestEffort bool
}

const maxBestEffortBytes = 64 << 20

func (r *Reservation) write(ev *Event, bestEffort bool) {
	if !r.used.CompareAndSwap(false, true) {
		return
	}
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	event := boundedEvent(*ev)
	if r.w.hasExports() {
		safe := event
		safe.Error = ""
		if err := encoder.Encode(safe); err == nil {
			r.w.fanOut(bytes.Clone(b.Bytes()))
		}
		b.Reset()
	}
	if !r.queued {
		return
	}
	err := encoder.Encode(event)
	if err != nil {
		<-r.w.slots
		r.w.log.Error("audit event marshal failed", "err", err)
		return
	}
	line := bytes.Clone(b.Bytes())
	if bestEffort && r.w.bestEffortBytes.Add(int64(len(line))) > maxBestEffortBytes {
		r.w.bestEffortBytes.Add(-int64(len(line)))
		<-r.w.slots
		r.w.Dropped.Add(1)
		return
	}
	w := r.w
	w.enqueueMu.Lock()
	select {
	case <-w.stop:
		w.enqueueMu.Unlock()
		if bestEffort {
			w.bestEffortBytes.Add(-int64(len(line)))
		}
		<-w.slots
		w.Dropped.Add(1)
		return
	default:
	}
	w.ch <- queuedEvent{line: line, bestEffort: bestEffort} // a slot is held, so ch has room
	w.enqueueMu.Unlock()
	w.signal()
}

func (w *Writer) signal() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Pending reports whether the reservation still holds its slot.
func (r *Reservation) Pending() bool { return r != nil && !r.used.Load() }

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
		w.log.Warn("audit event dropped", "event", cut(ev.Event, maxFieldBytes), "request_id", cut(ev.RequestID, maxFieldBytes), "err", err)
		return
	}
	r.write(ev, true)
}

func (w *Writer) takeBatchLocked() {
	for len(w.pending.data) < 64<<10 {
		select {
		case e := <-w.ch:
			if w.pending.count == 0 {
				w.pending.data = e.line
			} else {
				w.pending.data = append(w.pending.data, e.line...)
			}
			w.pending.count++
			if e.bestEffort {
				w.pending.bestEffort += int64(len(e.line))
			}
		default:
			return
		}
	}
}

// flushLocked retains the whole batch and all its reservations until the
// sink accepts it. If an error follows a partial write, offset records where
// repair must resume.
func (w *Writer) flushLocked() error {
	b := &w.pending
	if len(b.data) == 0 {
		return nil
	}
	n, err := w.out.Write(b.data[b.offset:])
	b.offset += n
	if err != nil {
		return err
	}
	if b.offset != len(b.data) {
		return io.ErrShortWrite
	}
	w.Written.Add(int64(b.count))
	w.bestEffortBytes.Add(-b.bestEffort)
	for range b.count {
		<-w.slots
	}
	*b = batch{}
	return nil
}

func (w *Writer) flushNextLocked() {
	w.takeBatchLocked()
	if err := w.flushLocked(); err != nil {
		w.setFail(err)
	}
}

func (w *Writer) loop() {
	defer close(w.done)
	for {
		select {
		case <-w.wake:
			w.mu.Lock()
			if w.Healthy() == nil {
				w.flushNextLocked()
				if len(w.ch) > 0 {
					w.signal()
				}
			}
			w.mu.Unlock()
		case <-w.stop:
			w.mu.Lock()
			for w.Healthy() == nil && len(w.ch) > 0 {
				w.flushNextLocked()
			}
			if w.regular && w.Healthy() != nil {
				if err := w.repairLocked(); err != nil {
					w.setFail(err)
				}
			}
			w.closed = true
			if w.f != nil {
				w.f.Close()
			}
			w.mu.Unlock()
			return
		}
	}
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
		w.stopping.Store(true)
		w.enqueueMu.Lock()
		close(w.stop)
		w.enqueueMu.Unlock()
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
