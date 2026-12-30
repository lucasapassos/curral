// Package partition plans fixed integer aggregates over an immutable snapshot.
package partition

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"strconv"
)

type Job struct {
	Name        string  `json:"name"`
	Database    string  `json:"database"`
	Schema      string  `json:"schema"`
	Table       string  `json:"table"`
	Key         string  `json:"key"`
	Value       string  `json:"value"`
	Cuts        []int64 `json:"cuts"`
	Parallelism int     `json:"parallelism"`
}

const MaxConfigBytes = 64 << 10

var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

func Parse(data []byte) (map[string]Job, error) {
	if len(data) > MaxConfigBytes {
		return nil, errors.New("partition configuration too large")
	}
	var cfg struct {
		Jobs []Job `json:"jobs"`
	}
	// All other fields reject their zero value during validation. A null
	// cut would otherwise silently turn into a legitimate boundary at zero.
	cut := json.UnmarshalFunc(func(raw []byte, dst *int64) error {
		n, err := strconv.ParseInt(string(raw), 10, 64)
		*dst = n
		return err
	})
	if err := json.Unmarshal(data, &cfg, json.RejectUnknownMembers(true), json.WithUnmarshalers(cut)); err != nil {
		return nil, fmt.Errorf("invalid partition configuration: %w", err)
	}
	if len(cfg.Jobs) < 1 || len(cfg.Jobs) > 64 {
		return nil, errors.New("expected 1 to 64 partition jobs")
	}
	jobs := make(map[string]Job, len(cfg.Jobs))
	for i, j := range cfg.Jobs {
		if err := j.validate(); err != nil {
			return nil, fmt.Errorf("job %d: %w", i+1, err)
		}
		if _, exists := jobs[j.Name]; exists {
			return nil, fmt.Errorf("duplicate job %q", j.Name)
		}
		jobs[j.Name] = j
	}
	return jobs, nil
}

func (j Job) validate() error {
	for _, s := range []string{j.Name, j.Database, j.Schema, j.Table, j.Key, j.Value} {
		if !identifier.MatchString(s) {
			return errors.New("expected simple identifiers of 1 to 64 characters")
		}
	}
	if len(j.Cuts) < 1 || len(j.Cuts) > 31 {
		return errors.New("expected 1 to 31 cuts")
	}
	for i := 1; i < len(j.Cuts); i++ {
		if j.Cuts[i] <= j.Cuts[i-1] {
			return errors.New("cuts must be strictly increasing")
		}
	}
	if j.Parallelism < 1 || j.Parallelism > min(8, len(j.Cuts)+1) {
		return errors.New("invalid partition parallelism")
	}
	return nil
}

// SQL returns one zero-based fragment, assigning null keys to fragment zero.
func (j Job) SQL(index int) (string, error) {
	if err := j.validate(); err != nil {
		return "", err
	}
	if index < 0 || index > len(j.Cuts) {
		return "", errors.New("partition index out of range")
	}
	return j.statement(index), nil
}

// ReferenceSQL returns the unsplit aggregate, or "" for an invalid job.
func (j Job) ReferenceSQL() string {
	if j.validate() != nil {
		return ""
	}
	return j.statement(-1)
}

func (j Job) statement(index int) string {
	key, value := `src."`+j.Key+`"`, `src."`+j.Value+`"`
	var fragment, where string
	if index >= 0 {
		fragment = fmt.Sprintf(", CAST(%d AS VARCHAR) AS fragment", index)
		switch index {
		case 0:
			where = fmt.Sprintf(" WHERE (%s IS NULL OR %s < %d)", key, key, j.Cuts[0])
		case len(j.Cuts):
			where = fmt.Sprintf(" WHERE %s >= %d", key, j.Cuts[index-1])
		default:
			where = fmt.Sprintf(" WHERE %s >= %d AND %s < %d", key, j.Cuts[index-1], key, j.Cuts[index])
		}
	}
	// FIRST retains the bound type even on empty input. Check it after
	// aggregation so a filter cannot suppress a type error. SUM(BIGINT)
	// accumulates in signed HUGEINT, sufficient for a BIGINT row count.
	return fmt.Sprintf(`SELECT CASE WHEN
 typeof(first(%[1]s)) IN ('TINYINT','SMALLINT','INTEGER','BIGINT') AND
 typeof(first(%[2]s)) IN ('TINYINT','SMALLINT','INTEGER','BIGINT')
 THEN CAST(count(*) AS VARCHAR) ELSE error('expected signed integer columns') END AS rows_count,
 CAST(count(%[2]s) AS VARCHAR) AS values_count,
 CAST(sum(CAST(%[2]s AS BIGINT)) AS VARCHAR) AS total%[3]s
 FROM "%[4]s"."%[5]s"."%[6]s" AS src%[7]s`, key, value, fragment, j.Database, j.Schema, j.Table, where)
}
