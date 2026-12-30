package docs

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	ErrNotFound = errors.New("document not found")
	// ErrPrecondition means If-Match named a version that is no longer current.
	ErrPrecondition = errors.New("document changed since it was read (If-Match does not match)")
)

// Limits applies to semantic document storage and its API. Zero disables
// the corresponding limit.
type Limits struct {
	MaxCount             int
	MaxBytes             int64
	MaxSQLs              int
	SQLValidationTimeout time.Duration
	MaxQuestionBytes     int
}

func DefaultLimits() Limits {
	return Limits{
		MaxCount: 10_000, MaxBytes: 256 << 20, MaxSQLs: 50,
		SQLValidationTimeout: 30 * time.Second, MaxQuestionBytes: 4 << 10,
	}
}

// LimitError identifies a write that would exceed a configured limit.
type LimitError struct{ message string }

func (e *LimitError) Error() string { return e.message }

var idRE = regexp.MustCompile(`^[a-z0-9]{8,64}$`)

// ValidID reports whether id can name a document file.
func ValidID(id string) bool { return idRE.MatchString(id) }

type entry struct {
	doc   Doc
	etag  string
	terms terms // for Search
	bytes int64 // length of the JSON file on disk
}

// Store keeps every document in memory and one file per document,
// <dir>/<id>.json, written atomically. Writes are serialized.
type Store struct {
	dir      string
	commitMu sync.Mutex   // serializes file changes and reloads
	mu       sync.RWMutex // protects the published index
	ids      map[string]entry
	bytes    int64 // total indexed file bytes, protected by commitMu
	limits   Limits
	log      *slog.Logger
	now      func() time.Time
}

// Open loads every document in dir, creating the directory if needed. A file
// that cannot be read or parsed is an error.
func Open(dir string) (*Store, error) {
	return OpenWithLimits(dir, DefaultLimits(), slog.Default())
}

// OpenWithLimits loads the store with the given limits, warning if existing
// data exceeds them. The same limits apply when the directory is reloaded.
func OpenWithLimits(dir string, limits Limits, log *slog.Logger) (*Store, error) {
	if dir == "" {
		return nil, fmt.Errorf("docs: no directory given")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("docs: %w", err)
	}
	if log == nil {
		log = slog.Default()
	}
	s := &Store{dir: dir, limits: limits, log: log, now: time.Now}
	if err := s.Reload(); err != nil {
		return nil, err
	}
	return s, nil
}

// Dir is the directory the documents live in.
func (s *Store) Dir() string { return s.dir }

// Limits returns the limits for this document store and its API.
func (s *Store) Limits() Limits { return s.limits }

// Reload re-reads the directory, picking up files edited by hand. On error
// the documents already loaded stay in effect.
func (s *Store) Reload() error {
	// Keep the disk snapshot and index swap serialized with API writes.
	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	files, err := filepath.Glob(filepath.Join(s.dir, "*.json"))
	if err != nil {
		return fmt.Errorf("docs: %w", err)
	}
	ids := make(map[string]entry, len(files))
	var totalBytes int64
	var maxSQLs int
	for _, path := range files {
		id := strings.TrimSuffix(filepath.Base(path), ".json")
		if !ValidID(id) {
			return fmt.Errorf("docs: %s: file name must be <id>.json with an id of 8-64 lowercase letters or digits", path)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("docs: %w", err)
		}
		var d Doc
		if err := json.Unmarshal(b, &d); err != nil {
			return fmt.Errorf("docs: %s: %w", path, err)
		}
		if err := d.normalize(); err != nil {
			return fmt.Errorf("docs: %s: %w", path, err)
		}
		d.ID = id
		size := int64(len(b))
		ids[id] = entry{d, etag(b), docTerms(d), size}
		totalBytes += size
		maxSQLs = max(maxSQLs, len(d.Context.SQLs))
	}
	s.ids, s.bytes = ids, totalBytes
	l := s.limits
	if l.MaxCount > 0 && len(ids) > l.MaxCount ||
		l.MaxBytes > 0 && totalBytes > l.MaxBytes ||
		l.MaxSQLs > 0 && maxSQLs > l.MaxSQLs {
		s.log.Warn("semantic document store loaded above configured limits",
			"documents", len(ids), "max_documents", l.MaxCount,
			"bytes", totalBytes, "max_bytes", l.MaxBytes,
			"largest_sql_count", maxSQLs, "max_sqls", l.MaxSQLs)
	}
	return nil
}

// Len is the number of documents.
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.ids)
}

// Get returns a document and its ETag.
func (s *Store) Get(id string) (Doc, string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.ids[id]
	if !ok {
		return Doc{}, "", ErrNotFound
	}
	return e.doc, e.etag, nil
}

// List returns the documents matching f, most recently updated first.
func (s *Store) List(f Filter) []Doc {
	out, _ := s.ListTagged(f)
	return out
}

// ListTagged is List with each document's ETag, in the same order.
func (s *Store) ListTagged(f Filter) ([]Doc, []string) {
	s.mu.RLock()
	hits := make([]entry, 0, len(s.ids))
	for _, e := range s.ids {
		if e.doc.Matches(f) {
			hits = append(hits, e)
		}
	}
	s.mu.RUnlock()
	slices.SortFunc(hits, func(a, b entry) int {
		if c := b.doc.Header.UpdatedAt.Compare(a.doc.Header.UpdatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.doc.ID, b.doc.ID)
	})
	out, tags := make([]Doc, len(hits)), make([]string, len(hits))
	for i, e := range hits {
		out[i], tags[i] = e.doc, e.etag
	}
	return out, tags
}

// Count returns, for each qualified table name in tables, how many
// documents passing allow (every one when nil) are about it: a document
// counts when one of its tables fits the name as a Filter by that name
// would find the document (the same name, or either the last parts of the
// other), and once however many of its names fit. Keys are the names as
// given.
func (s *Store) Count(tables []string, allow func(Doc) bool) map[string]int {
	// A document name fits a given name by being its last parts (bySuffix)
	// or by ending with it (given).
	bySuffix, given := map[string][]string{}, map[string]bool{}
	for _, t := range tables {
		t = strings.ToLower(t)
		given[t] = true
		indexAs(bySuffix, t)
	}
	counts := make(map[string]int, len(tables))
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, e := range s.ids {
		if allow != nil && !allow(e.doc) {
			continue
		}
		seen := map[string]bool{}
		for _, n := range e.doc.Context.Tables {
			n = strings.ToLower(strings.TrimSpace(n))
			fits := bySuffix[n]
			for _, k := range suffixes(n)[1:] {
				if given[k] {
					fits = append(fits, k)
				}
			}
			for _, t := range fits {
				if !seen[t] {
					seen[t] = true
					counts[t]++
				}
			}
		}
	}
	// Keys as given: the index lowercased them.
	out := make(map[string]int, len(counts))
	for _, t := range tables {
		if n := counts[strings.ToLower(t)]; n > 0 {
			out[t] = n
		}
	}
	return out
}

// Check vets a write against a snapshot: old is the current document
// (nil on create), next the one about to be saved (nil on delete). An error
// cancels the write and is returned as is. A check may rewrite next's
// tables and schemas (to qualified names); what it leaves is saved.
type Check func(old, next *Doc) error

// CheckSQLCount allows an oversized document to keep or reduce its existing
// number of SQL examples. Call it before optional SQL validation.
func (s *Store) CheckSQLCount(old, next *Doc) error {
	if next == nil {
		return nil
	}
	n := len(next.Context.SQLs)
	if limit := s.limits.MaxSQLs; limit > 0 && n > limit &&
		(old == nil || n > len(old.Context.SQLs)) {
		return &LimitError{fmt.Sprintf("document has %d SQL examples, exceeding the limit of %d", n, limit)}
	}
	return nil
}

// CommitGuard runs after validation and version checks, with other commits
// serialized. It can wait for audit capacity without blocking index reads.
type CommitGuard func() error

func runCommitGuards(guards []CommitGuard) error {
	for _, guard := range guards {
		if err := guard(); err != nil {
			return err
		}
	}
	return nil
}

// Create stores a new document written by user.
func (s *Store) Create(in Doc, user string, check Check, guards ...CommitGuard) (Doc, string, error) {
	return s.CreateAs(in, user, AuthorNamespace{}, check, guards...)
}

// CreateAs stores a document and records the authenticated author's namespace.
func (s *Store) CreateAs(in Doc, user string, namespace AuthorNamespace, check Check, guards ...CommitGuard) (Doc, string, error) {
	if err := in.normalize(); err != nil {
		return Doc{}, "", err
	}
	now := s.now().UTC()
	d := Doc{ID: newID(now), Header: in.Header, Context: in.Context}
	d.Header.Author, d.Header.AuthorNamespace = user, namespace
	d.Header.CreatedAt, d.Header.UpdatedAt, d.Header.UpdatedBy = now, now, ""
	if check != nil {
		if err := check(nil, &d); err != nil {
			return Doc{}, "", err
		}
	}
	if err := s.CheckSQLCount(nil, &d); err != nil {
		return Doc{}, "", err
	}
	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	if limit := s.limits.MaxCount; limit > 0 && len(s.ids) >= limit {
		return Doc{}, "", &LimitError{fmt.Sprintf("document store has %d documents, reaching the limit of %d", len(s.ids), limit)}
	}
	return s.write(d, 0, guards)
}

// Replace overwrites the writer's fields of a document. ifMatch, when not
// empty, must be its current ETag (or "*").
func (s *Store) Replace(id string, in Doc, user, ifMatch string, check Check, guards ...CommitGuard) (Doc, string, error) {
	return s.update(id, user, ifMatch, check, guards, func(Doc) (Doc, error) { return in, nil })
}

// Patch applies an RFC 7396 JSON merge patch to the writer's fields.
func (s *Store) Patch(id string, patch []byte, user, ifMatch string, check Check, guards ...CommitGuard) (Doc, string, error) {
	var p any
	if err := json.Unmarshal(patch, &p); err != nil {
		return Doc{}, "", invalid("invalid merge patch: %v", err)
	}
	if _, ok := p.(map[string]any); !ok {
		return Doc{}, "", invalid("merge patch must be a JSON object")
	}
	return s.update(id, user, ifMatch, check, guards, func(cur Doc) (Doc, error) {
		b, err := json.Marshal(mergePatch(cur.userFields(), p))
		if err != nil {
			return Doc{}, err
		}
		return Decode(b)
	})
}

func (s *Store) update(id, user, ifMatch string, check Check, guards []CommitGuard, change func(Doc) (Doc, error)) (Doc, string, error) {
	s.mu.RLock()
	e, ok := s.ids[id]
	s.mu.RUnlock()
	if !ok {
		return Doc{}, "", ErrNotFound
	}
	if !ETagMatches(ifMatch, e.etag) {
		return Doc{}, "", ErrPrecondition
	}
	in, err := change(e.doc)
	if err != nil {
		return Doc{}, "", err
	}
	if err := in.normalize(); err != nil {
		return Doc{}, "", err
	}
	d := Doc{ID: id, Header: in.Header, Context: in.Context}
	d.Header.Author, d.Header.AuthorNamespace = e.doc.Header.Author, e.doc.Header.AuthorNamespace
	d.Header.CreatedAt = e.doc.Header.CreatedAt
	d.Header.UpdatedAt, d.Header.UpdatedBy = s.now().UTC(), user
	if check != nil {
		if err := check(&e.doc, &d); err != nil {
			return Doc{}, "", err
		}
	}
	if err := s.CheckSQLCount(&e.doc, &d); err != nil {
		return Doc{}, "", err
	}
	// Commit only the version the change and policy checked.
	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	if cur, ok := s.ids[id]; !ok || cur.etag != e.etag {
		return Doc{}, "", ErrPrecondition
	}
	return s.write(d, e.bytes, guards)
}

// Delete removes a document.
func (s *Store) Delete(id, ifMatch string, check Check, guards ...CommitGuard) error {
	s.mu.RLock()
	e, ok := s.ids[id]
	s.mu.RUnlock()
	if !ok {
		return ErrNotFound
	}
	if !ETagMatches(ifMatch, e.etag) {
		return ErrPrecondition
	}
	if check != nil {
		if err := check(&e.doc, nil); err != nil {
			return err
		}
	}
	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	if cur, ok := s.ids[id]; !ok || cur.etag != e.etag {
		return ErrPrecondition
	}
	if err := runCommitGuards(guards); err != nil {
		return err
	}
	if err := os.Remove(s.path(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("docs: %w", err)
	}
	s.mu.Lock()
	delete(s.ids, id)
	s.mu.Unlock()
	s.bytes -= e.bytes
	return nil
}

// write saves d (temp file, fsync, rename) and indexes it. commitMu must be held.
func (s *Store) write(d Doc, oldBytes int64, guards []CommitGuard) (Doc, string, error) {
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return Doc{}, "", err
	}
	b = append(b, '\n')
	size := int64(len(b))
	totalBytes := s.bytes - oldBytes + size
	if limit := s.limits.MaxBytes; limit > 0 && totalBytes > limit && size > oldBytes {
		return Doc{}, "", &LimitError{fmt.Sprintf("document store would use %d bytes, exceeding the limit of %d bytes", totalBytes, limit)}
	}
	if err := runCommitGuards(guards); err != nil {
		return Doc{}, "", err
	}
	tmp, err := os.CreateTemp(s.dir, "."+d.ID+".*.tmp")
	if err != nil {
		return Doc{}, "", fmt.Errorf("docs: %w", err)
	}
	defer os.Remove(tmp.Name()) // no-op after the rename
	if err = tmp.Chmod(0o640); err == nil {
		if _, err = tmp.Write(b); err == nil {
			err = tmp.Sync()
		}
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), s.path(d.ID))
	}
	if err != nil {
		return Doc{}, "", fmt.Errorf("docs: %w", err)
	}
	if dir, err := os.Open(s.dir); err == nil {
		dir.Sync() // persist the rename; best effort
		dir.Close()
	}
	tag := etag(b)
	e := entry{d, tag, docTerms(d), size}
	s.mu.Lock()
	s.ids[d.ID] = e
	s.mu.Unlock()
	s.bytes = totalBytes
	return d, tag, nil
}

func (s *Store) path(id string) string { return filepath.Join(s.dir, id+".json") }

// ETagMatches reports whether an If-Match (or If-None-Match) header names
// tag: no header and "*" match anything, otherwise one of the listed tags,
// weak or not, must be it.
func ETagMatches(ifMatch, tag string) bool {
	if ifMatch == "" || ifMatch == "*" {
		return true
	}
	for c := range strings.SplitSeq(ifMatch, ",") {
		if strings.TrimPrefix(strings.TrimSpace(c), "W/") == tag {
			return true
		}
	}
	return false
}

func etag(b []byte) string {
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

// newID is time-ordered (milliseconds) plus 64 random bits.
func newID(now time.Time) string {
	var b [8]byte
	rand.Read(b[:])
	return fmt.Sprintf("%011x%s", now.UnixMilli(), hex.EncodeToString(b[:]))
}
