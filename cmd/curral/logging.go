package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/server"
	"gopkg.in/yaml.v3"
)

type eventOptions struct {
	Enabled    bool          `yaml:"enabled"`
	BufferSize int           `yaml:"buffer_size"`
	Heartbeat  time.Duration `yaml:"heartbeat"`
}

type loggingConfig struct {
	SQL     string             `yaml:"sql"`
	Queue   int                `yaml:"queue"`
	Sinks   []audit.SinkConfig `yaml:"sinks"`
	Events  eventOptions       `yaml:"events"`
	History struct {
		Enabled bool   `yaml:"enabled"`
		Path    string `yaml:"path"`
	} `yaml:"history"`
	file   string
	source *audit.SinkConfig
}

// Preserve explicit flags (including --audit-log="") across SIGHUP.
type loggingOverrides struct {
	file, sql *string
	queue     *int
	env       map[string]string
}

func (f *serveFlags) configureLogging(fs *flag.FlagSet) error {
	if f.logging == "" {
		return nil
	}
	o := loggingOverrides{env: make(map[string]string)}
	fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "audit-log":
			o.file = &f.auditLog
		case "audit-sql":
			o.sql = &f.auditSQL
		case "audit-queue":
			o.queue = &f.auditQueue
		}
	})
	f.overrides = o
	c, err := f.readLogging()
	if err != nil {
		return err
	}
	f.outputs = c
	f.auditLog, f.auditSQL, f.auditQueue = c.file, c.SQL, c.Queue
	return nil
}

func (f *serveFlags) readLogging() (loggingConfig, error) {
	c := loggingConfig{SQL: server.AuditSQLRedacted, Queue: 4096, Events: eventOptions{BufferSize: 1024, Heartbeat: 15 * time.Second}}
	file, err := os.Open(f.logging)
	if err != nil {
		return c, err
	}
	defer file.Close()
	dec := yaml.NewDecoder(file)
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("logging: %w", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return c, errors.New("logging: expected one YAML document")
	}
	o := f.overrides
	if o.sql != nil {
		c.SQL = *o.sql
	}
	if o.queue != nil {
		c.Queue = *o.queue
	}
	switch c.SQL {
	case server.AuditSQLFull, server.AuditSQLRedacted, server.AuditSQLHash:
	default:
		return c, errors.New("logging: sql must be redacted, full or hash")
	}
	if c.Queue < 1 || c.Queue > 1000000 || c.Events.BufferSize < 1 || c.Events.BufferSize > 1000000 || c.Events.Heartbeat <= 0 {
		return c, errors.New("logging: queue and buffer_size must be 1..1000000 and heartbeat must be positive")
	}
	// Expand decoded strings, so credentials cannot change the YAML structure.
	expand := func(fields ...*string) error {
		for _, field := range fields {
			value, err := config.ExpandEnvWith(*field, func(name string) (string, bool) {
				if v, ok := o.env[name]; ok {
					return v, true
				}
				v, ok := os.LookupEnv(name)
				if ok {
					o.env[name] = v
				}
				return v, ok
			})
			if err != nil {
				return err
			}
			*field = value
		}
		return nil
	}
	if err := expand(&c.History.Path); err != nil {
		return c, err
	}
	var sinks []audit.SinkConfig
	seen := map[string]bool{}
	for _, s := range c.Sinks {
		if err := expand(&s.Path, &s.URL, &s.Token, &s.Endpoint, &s.Region, &s.AccessKeyID, &s.SecretAccessKey); err != nil {
			return c, err
		}
		key := "parquet:" + strings.TrimRight(s.Path, "/")
		switch s.Type {
		case "file", "stdout":
			if s.Type == "stdout" {
				s.Path = "-"
			}
			if s.Path == "" || c.file != "" || (s.Format != "" && s.Format != "jsonl") {
				return c, errors.New("logging: specify one JSONL file path or stdout")
			}
			c.file = s.Path
			continue
		case "http":
			key = "http:" + s.URL
		case "parquet", "s3", "r2":
			s.ExtensionDir = f.extensionDir
			s.TempDir = f.tempDir
		default:
			return c, errors.New("logging: expected file, stdout, http, parquet, s3 or r2 sink")
		}
		if seen[key] {
			return c, errors.New("logging: duplicate destination")
		}
		seen[key] = true
		sinks = append(sinks, s)
	}
	if o.file != nil {
		c.file = *o.file
	}
	c.Sinks = sinks
	if err := audit.ValidateSinks(sinks); err != nil {
		return c, err
	}
	if c.History.Enabled {
		for _, s := range sinks {
			if s.Type == "http" || (c.History.Path != "" && strings.TrimRight(c.History.Path, "/") != strings.TrimRight(s.Path, "/")) {
				continue
			}
			if c.source != nil {
				return c, errors.New("logging: choose history.path when using multiple Parquet sinks")
			}
			source := s
			source.BatchSize, source.FlushInterval = 0, 0
			c.source = &source
		}
		if c.source == nil {
			return c, errors.New("logging: history requires a matching Parquet, S3 or R2 sink")
		}
	}
	return c, nil
}

func (f *serveFlags) reloadLogging(w *audit.Writer, s *server.Server) error {
	next, err := f.readLogging()
	if err != nil {
		return err
	}
	old := f.outputs
	if next.Queue != old.Queue || next.Events != old.Events || !reflect.DeepEqual(next.source, old.source) ||
		(old.file == "") != (next.file == "") || (w == nil) != (next.file == "" && len(next.Sinks) == 0) {
		return errors.New("changes to queue, events, history or enabling/disabling local or all audit outputs require restart")
	}
	if w != nil && (old.file != next.file || !reflect.DeepEqual(old.Sinks, next.Sinks)) {
		if err := w.ReplaceOutputs(next.file, next.Sinks); err != nil {
			return err
		}
	}
	s.SetAuditSQLMode(next.SQL)
	f.outputs = next
	return nil
}
