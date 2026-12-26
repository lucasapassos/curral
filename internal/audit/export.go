package audit

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	exportAttempts   = 3
	exportTimeout    = 10 * time.Second
	exportBatchBytes = 8 << 20
)

type exportBatch struct {
	id   string
	data []byte
}

type exportSink interface {
	send(context.Context, exportBatch) error
	close()
}

type exportWorker struct {
	kind   string
	sink   exportSink
	input  chan []byte
	done   chan struct{}
	cancel context.CancelFunc
}

func prepareWorkers(queue int, configs []SinkConfig) ([]*exportWorker, error) {
	workers := make([]*exportWorker, 0, len(configs))
	for i, config := range configs {
		sink, err := newExportSink(config)
		if err != nil {
			return nil, fmt.Errorf("audit export sink %d: %w", i+1, err)
		}
		workers = append(workers, &exportWorker{
			kind:  config.Type,
			sink:  sink,
			input: make(chan []byte, queue),
			done:  make(chan struct{}),
		})
	}
	return workers, nil
}

// ValidateSinks checks export configuration without accessing any destination.
func ValidateSinks(configs []SinkConfig) error {
	for i, config := range configs {
		if _, err := newExportSink(config); err != nil {
			return fmt.Errorf("audit export sink %d: %w", i+1, err)
		}
	}
	return nil
}

func newExportSink(config SinkConfig) (exportSink, error) {
	if config.BatchSize < 0 || config.BatchSize > 1000000 || config.FlushInterval < 0 {
		return nil, errors.New("invalid batch size or flush interval")
	}
	switch config.Type {
	case "http":
		if config.Format != "" && config.Format != "ndjson" {
			return nil, errors.New("HTTP export format must be ndjson")
		}
		endpoint, err := url.Parse(config.URL)
		if err != nil || endpoint.Hostname() == "" || endpoint.User != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") {
			return nil, errors.New("HTTP export requires an HTTP or HTTPS URL")
		}
		return &httpExport{
			url:   config.URL,
			token: config.Token,
			client: http.Client{
				CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
			},
		}, nil
	case "parquet", "s3", "r2":
		return newParquetExport(config)
	default:
		return nil, errors.New("unsupported audit export type")
	}
}

func (w *Writer) startWorkers(workers []*exportWorker, configs []SinkConfig) {
	for i, worker := range workers {
		cfg := configs[i]
		if cfg.BatchSize <= 0 {
			cfg.BatchSize = 500
		}
		if cfg.FlushInterval <= 0 {
			cfg.FlushInterval = 5 * time.Second
		}
		ctx, cancel := context.WithCancel(context.Background())
		worker.cancel = cancel
		go worker.run(ctx, w, cfg.BatchSize, cfg.FlushInterval)
	}
}

// Retired workers drain concurrently under a shared cancellation deadline.
func retireWorkers(workers []*exportWorker) {
	timer := time.AfterFunc(exportTimeout, func() {
		for _, worker := range workers {
			worker.cancel()
		}
	})
	defer timer.Stop()
	for _, worker := range workers {
		close(worker.input)
	}
	for _, worker := range workers {
		<-worker.done
		worker.cancel()
	}
}

func (w *Writer) hasExports() bool {
	w.exportsMu.RLock()
	defer w.exportsMu.RUnlock()
	return len(w.exports) > 0
}

func (w *Writer) fanOut(line []byte) {
	w.exportsMu.RLock()
	defer w.exportsMu.RUnlock()
	for _, worker := range w.exports {
		select {
		case worker.input <- line:
		default:
			w.ExportDropped.Add(1)
		}
	}
}

func (worker *exportWorker) run(ctx context.Context, w *Writer, batchSize int, interval time.Duration) {
	defer close(worker.done)
	defer worker.sink.close()
	timer := time.NewTicker(interval)
	defer timer.Stop()

	var data bytes.Buffer
	count := 0
	flush := func() {
		if count > 0 {
			worker.flush(ctx, w, exportBatch{id: rand.Text(), data: data.Bytes()}, count)
			data = bytes.Buffer{}
			count = 0
		}
	}
	for {
		if ctx.Err() != nil {
			// Cancellation begins only after the worker has been detached.
			w.ExportDropped.Add(int64(count + len(worker.input)))
			return
		}
		select {
		case <-ctx.Done():
		case line, ok := <-worker.input:
			if !ok {
				flush()
				return
			}
			if count > 0 && data.Len()+len(line) > exportBatchBytes {
				flush()
			}
			if count == 0 {
				timer.Reset(interval)
			}
			data.Write(line)
			count++
			if count >= batchSize || data.Len() >= exportBatchBytes {
				flush()
			}
		case <-timer.C:
			flush()
		}
	}
}

type permanentExportError struct {
	error
}

func (worker *exportWorker) flush(ctx context.Context, w *Writer, batch exportBatch, count int) {
	var err error
	for attempt := range exportAttempts {
		if attempt > 0 {
			timer := time.NewTimer(time.Duration(attempt) * 250 * time.Millisecond)
			select {
			case <-ctx.Done():
			case <-timer.C:
			}
			timer.Stop()
		}
		if ctx.Err() != nil {
			break
		}
		attemptCtx, cancel := context.WithTimeout(ctx, exportTimeout)
		err = worker.sink.send(attemptCtx, batch)
		cancel()
		if err == nil {
			w.ExportWritten.Add(int64(count))
			return
		}
		w.ExportErrors.Add(1)
		var permanent permanentExportError
		if errors.As(err, &permanent) {
			break
		}
	}
	w.ExportDropped.Add(int64(count))
	if err != nil {
		w.log.Warn("audit export batch dropped", "sink", worker.kind, "events", count, "err", err)
	}
}

type httpExport struct {
	url    string
	token  string
	client http.Client
}

func (h *httpExport) send(ctx context.Context, batch exportBatch) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url, bytes.NewReader(batch.data))
	if err != nil {
		return permanentExportError{errors.New("could not construct HTTP export request")}
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	req.Header.Set("Idempotency-Key", batch.id)
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return errors.New("HTTP export request failed")
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	err = fmt.Errorf("HTTP export returned status %d", resp.StatusCode)
	if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusRequestTimeout {
		return permanentExportError{err}
	}
	return err
}

func (h *httpExport) close() {}

func sqlLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
