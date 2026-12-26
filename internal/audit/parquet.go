package audit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/duckdb/duckdb-go/v2"
)

type parquetExport struct {
	config SinkConfig
	db     *sql.DB
}

func newParquetExport(cfg SinkConfig) (*parquetExport, error) {
	if cfg.Format != "" && cfg.Format != "parquet" {
		return nil, errors.New("Parquet export format must be parquet")
	}
	if cfg.Path == "" {
		return nil, errors.New("Parquet export requires a directory or S3 prefix")
	}
	if strings.HasPrefix(cfg.Path, "s3://") {
		target, err := url.Parse(cfg.Path)
		if err != nil || target.Hostname() == "" || target.User != nil || target.Port() != "" || target.RawQuery != "" || target.Fragment != "" {
			return nil, errors.New("invalid S3 export prefix")
		}
		if _, _, err = objectEndpoint(cfg.Endpoint); err != nil {
			return nil, err
		}
		if (cfg.AccessKeyID == "") != (cfg.SecretAccessKey == "") {
			return nil, errors.New("S3 export credentials require both access key ID and secret access key")
		}
		if cfg.Type == "r2" && cfg.Endpoint == "" {
			return nil, errors.New("R2 export requires an endpoint")
		}
	} else {
		if cfg.Type == "s3" || cfg.Type == "r2" || strings.Contains(cfg.Path, "://") {
			return nil, errors.New("object exports require an s3:// prefix")
		}
		absolute, err := filepath.Abs(cfg.Path)
		if err != nil {
			return nil, errors.New("invalid Parquet export directory")
		}
		cfg.Path = absolute
	}
	return &parquetExport{config: cfg}, nil
}

// ParquetColumn specifies one column shared by audit Parquet batches.
type ParquetColumn struct {
	Name string
	Type string
}

// ParquetColumns returns the stable columns available in new audit batches.
func ParquetColumns() []ParquetColumn {
	event := reflect.TypeFor[Event]()
	columns := make([]ParquetColumn, 0, event.NumField())
	for i := range event.NumField() {
		field := event.Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		fieldType := field.Type
		if fieldType.Kind() == reflect.Pointer {
			fieldType = fieldType.Elem()
		}
		var sqlType string
		switch fieldType {
		case reflect.TypeFor[time.Time]():
			sqlType = "TIMESTAMPTZ"
		case reflect.TypeFor[[]string]():
			sqlType = "VARCHAR[]"
		default:
			switch fieldType.Kind() {
			case reflect.Bool:
				sqlType = "BOOLEAN"
			case reflect.Int, reflect.Int64:
				sqlType = "BIGINT"
			case reflect.Float64:
				sqlType = "DOUBLE"
			case reflect.String:
				sqlType = "VARCHAR"
			default:
				sqlType = "JSON"
			}
		}
		columns = append(columns, ParquetColumn{Name: name, Type: sqlType})
	}
	return columns
}

func parquetJSONColumns() string {
	columns := ParquetColumns()
	pairs := make([]string, 0, len(columns))
	for _, col := range columns {
		pairs = append(pairs, sqlLiteral(col.Name)+": "+sqlLiteral(col.Type))
	}
	return "{" + strings.Join(pairs, ", ") + "}"
}

func objectEndpoint(endpoint string) (host string, secure bool, err error) {
	if endpoint == "" {
		return "", true, nil
	}
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		(parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", false, errors.New("invalid S3 export endpoint")
	}
	return parsed.Host, parsed.Scheme == "https", nil
}

// OpenParquetDB creates an isolated DuckDB instance for audit Parquet I/O.
func OpenParquetDB(ctx context.Context, cfg SinkConfig) (*sql.DB, error) {
	connector, err := duckdb.NewConnector("", nil)
	if err != nil {
		return nil, errors.New("could not initialize audit Parquet database")
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	if err := configureParquetDB(ctx, db, cfg); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func configureParquetDB(ctx context.Context, db *sql.DB, cfg SinkConfig) error {
	if _, err := db.ExecContext(ctx, "SET threads = 1"); err != nil {
		return errors.New("could not configure audit Parquet database")
	}
	if cfg.TempDir != "" {
		if _, err := db.ExecContext(ctx, "SET temp_directory = "+sqlLiteral(cfg.TempDir)); err != nil {
			return errors.New("could not configure audit Parquet temporary directory")
		}
	}
	if !strings.HasPrefix(cfg.Path, "s3://") {
		return nil
	}
	if cfg.ExtensionDir != "" {
		if _, err := db.ExecContext(ctx, "SET extension_directory = "+sqlLiteral(cfg.ExtensionDir)); err != nil {
			return errors.New("could not configure audit Parquet extension directory")
		}
	}
	if _, err := db.ExecContext(ctx, "LOAD httpfs"); err != nil {
		if _, err := db.ExecContext(ctx, "INSTALL httpfs; LOAD httpfs"); err != nil {
			return errors.New("could not load the httpfs extension for audit Parquet storage")
		}
	}
	if _, err := db.ExecContext(ctx, "SET http_timeout = 5; SET http_retries = 0"); err != nil {
		return errors.New("could not configure audit Parquet storage timeout")
	}
	host, secure, err := objectEndpoint(cfg.Endpoint)
	if err != nil {
		return err
	}
	region := cfg.Region
	if region == "" {
		region = "us-east-1"
		if cfg.Type == "r2" || strings.HasSuffix(host, ".r2.cloudflarestorage.com") {
			region = "auto"
		}
	}
	options := []string{"TYPE s3", "REGION " + sqlLiteral(region)}
	if cfg.AccessKeyID != "" {
		options = append(options, "KEY_ID "+sqlLiteral(cfg.AccessKeyID), "SECRET "+sqlLiteral(cfg.SecretAccessKey))
	}
	if host != "" {
		options = append(options, "ENDPOINT "+sqlLiteral(host), "URL_STYLE 'path'", fmt.Sprintf("USE_SSL %t", secure))
	}
	if _, err := db.ExecContext(ctx, "CREATE TEMPORARY SECRET audit_s3 ("+strings.Join(options, ", ")+")"); err != nil {
		return errors.New("could not configure audit Parquet storage credentials")
	}
	return nil
}

func (p *parquetExport) send(ctx context.Context, batch exportBatch) error {
	remote := strings.HasPrefix(p.config.Path, "s3://")
	base := p.config.TempDir
	if !remote {
		base = p.config.Path
		if err := os.MkdirAll(base, 0o700); err != nil {
			return errors.New("could not prepare audit Parquet directory")
		}
	}
	dir, err := os.MkdirTemp(base, ".audit-export-")
	if err != nil {
		return errors.New("could not create audit Parquet staging directory")
	}
	defer os.RemoveAll(dir)

	source := filepath.Join(dir, "batch.ndjson")
	if err := os.WriteFile(source, batch.data, 0o600); err != nil {
		return errors.New("could not stage audit Parquet batch")
	}
	filename := "audit-" + batch.id + ".parquet"
	target := filepath.Join(dir, filename)
	if remote {
		target = strings.TrimRight(p.config.Path, "/") + "/" + filename
	}
	if p.db == nil {
		p.db, err = OpenParquetDB(ctx, p.config)
		if err != nil {
			return err
		}
	}
	query := "COPY (SELECT * FROM read_ndjson(" + sqlLiteral(source) + ", columns = " + parquetJSONColumns() +
		")) TO " + sqlLiteral(target) + " (FORMAT PARQUET, COMPRESSION ZSTD)"
	if _, err := p.db.ExecContext(ctx, query); err != nil {
		return errors.New("could not write audit Parquet batch")
	}
	if !remote {
		if err := os.Chmod(target, 0o600); err != nil {
			return errors.New("could not set audit Parquet file permissions")
		}
		if err := os.Rename(target, filepath.Join(base, filename)); err != nil {
			return errors.New("could not publish audit Parquet batch")
		}
	}
	return nil
}

func (p *parquetExport) close() {
	if p.db != nil {
		p.db.Close()
	}
}
