package docs

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoreCountLimit(t *testing.T) {
	s, err := OpenWithLimits(t.TempDir(), Limits{MaxCount: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Both creates reach the commit concurrently, and only one fits.
	atCommit := make(chan struct{}, 2)
	resume := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, _, err := s.Create(sample("orders"), "ana", func(_, _ *Doc) error {
				atCommit <- struct{}{}
				<-resume
				return nil
			})
			results <- err
		}()
	}
	for range 2 {
		select {
		case <-atCommit:
		case <-time.After(2 * time.Second):
			close(resume)
			t.Fatal("creates did not reach validation concurrently")
		}
	}
	close(resume)
	var succeeded int
	for range 2 {
		if err := <-results; err == nil {
			succeeded++
		} else {
			var limit *LimitError
			if !errors.As(err, &limit) {
				t.Fatalf("unexpected create error: %v", err)
			}
		}
	}
	if succeeded != 1 || s.Len() != 1 {
		t.Fatalf("%d creates succeeded, store has %d documents", succeeded, s.Len())
	}
	d := s.List(Filter{})[0]
	if err := s.Delete(d.ID, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Create(sample("room after delete"), "ana", nil); err != nil {
		t.Fatal(err)
	}
}

func TestStoreByteLimit(t *testing.T) {
	dir := t.TempDir()
	now := func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
	document := sample("orders")
	document.Context.Body = strings.Repeat("orders ", 20) + "rows"
	open := func(limits Limits) *Store {
		t.Helper()
		s, err := OpenWithLimits(dir, limits, nil)
		if err != nil {
			t.Fatal(err)
		}
		s.now = now
		return s
	}
	s := open(Limits{})
	d, _, err := s.Create(document, "ana", nil)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(s.path(d.ID))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(d.ID, "", nil); err != nil {
		t.Fatal(err)
	}
	s = open(Limits{MaxBytes: info.Size()})
	d, _, err = s.Create(document, "ana", nil)
	if err != nil {
		t.Fatalf("create at the exact byte limit: %v", err)
	}
	if _, _, err := s.Create(sample("another"), "ana", nil); err == nil {
		t.Fatal("create grew the store beyond the byte limit")
	}
	if _, _, err := s.Replace(d.ID, document, "ana", "", nil); err == nil {
		t.Fatal("update grew the store beyond the byte limit through its metadata")
	}
	if err := s.Delete(d.ID, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Create(document, "ana", nil); err != nil {
		t.Fatalf("delete did not free bytes: %v", err)
	}
}

func TestStoreLoadsAndRepairsOversizedDocuments(t *testing.T) {
	dir := t.TempDir()
	unlimited, err := OpenWithLimits(dir, Limits{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	in := sample("oversized")
	in.Context.Body = strings.Repeat("orders ", 200) + "rows"
	in.Context.SQLs = []SQL{{SQL: "SELECT 1"}, {SQL: "SELECT 2"}}
	d, _, err := unlimited.Create(in, "ana", nil)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := unlimited.Create(sample("another"), "ana", nil)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	s, err := OpenWithLimits(dir, Limits{MaxCount: 1, MaxBytes: 1024, MaxSQLs: 1}, slog.New(slog.NewTextHandler(&log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
	checkWarning := func() {
		t.Helper()
		for _, field := range []string{"documents=2", "max_documents=1", "bytes=", "max_bytes=1024", "largest_sql_count=2", "max_sqls=1"} {
			if !strings.Contains(log.String(), field) {
				t.Errorf("warning lacks %q: %s", field, log.String())
			}
		}
	}
	checkWarning()
	log.Reset()
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	checkWarning()
	if _, _, err := s.Create(sample("refused"), "ana", nil); err == nil {
		t.Fatal("create on an already oversized store succeeded")
	}
	if _, _, err := s.Replace(d.ID, in, "ana", "", nil); err == nil {
		t.Fatal("a write grew the file while already above the byte limit")
	}
	// Shrinking the file is allowed even if the store and the example count
	// remain above their limits.
	in.Context.Body = strings.Repeat("orders ", 120) + "rows"
	if _, _, err := s.Replace(d.ID, in, "ana", "", nil); err != nil {
		t.Fatalf("shrinking an oversized file without adding examples: %v", err)
	}
	if _, _, err := s.Replace(d.ID, in, "ana", "", nil); err != nil {
		t.Fatalf("editing an oversized file without growing it: %v", err)
	}
	in.Context.Body = "short"
	in.Context.SQLs = append(in.Context.SQLs, SQL{SQL: "SELECT 3"})
	var limit *LimitError
	if _, _, err := s.Replace(d.ID, in, "ana", "", nil); !errors.As(err, &limit) || !strings.Contains(err.Error(), "SQL examples") {
		t.Fatalf("growing the oversized SQL list: %v", err)
	}
	in.Context.SQLs = in.Context.SQLs[:1]
	if _, _, err := s.Replace(d.ID, in, "ana", "", nil); err != nil {
		t.Fatalf("reduce to exactly one example: %v", err)
	}
	if err := s.Delete(second.ID, "", nil); err != nil {
		t.Fatalf("delete in oversized store: %v", err)
	}
}

func sample(title string) Doc {
	return Doc{
		Header: Header{Title: title, Description: " Revenue per month ", UsedFor: []string{"finance", " "}},
		Context: Context{
			Tables: []string{"sales.main.orders"},
			Body:   "orders.amount is the gross value.",
			SQLs:   []SQL{{SQL: "SELECT sum(amount) FROM sales.main.orders", Description: "total"}},
		},
	}
}

func TestCreateGetPersist(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	in := sample("Monthly revenue")
	in.Header.Author = "forged" // server-set fields are ignored
	d, tag, err := s.Create(in, "ana", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !ValidID(d.ID) || tag == "" {
		t.Fatalf("id %q etag %q", d.ID, tag)
	}
	if d.Header.Author != "ana" || d.Header.CreatedAt.IsZero() || !d.Header.CreatedAt.Equal(d.Header.UpdatedAt) {
		t.Fatalf("header %+v", d.Header)
	}
	if d.Header.Description != "Revenue per month" || len(d.Header.UsedFor) != 1 {
		t.Fatalf("not normalized: %+v", d.Header)
	}

	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != d.ID+".json" {
		t.Fatalf("files %v", entries)
	}

	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, tag2, err := s2.Get(d.ID)
	if err != nil || tag2 != tag || got.Header.Title != "Monthly revenue" || got.Header.Author != "ana" {
		t.Fatalf("reopened: %+v %q %v", got, tag2, err)
	}
}

func TestValidation(t *testing.T) {
	s, _ := Open(t.TempDir())
	for name, mod := range map[string]func(*Doc){
		"no title": func(d *Doc) { d.Header.Title = "  " },
		"no body":  func(d *Doc) { d.Context.Body = "" },
		"long":     func(d *Doc) { d.Header.Title = strings.Repeat("x", MaxTitle+1) },
		"no sql":   func(d *Doc) { d.Context.SQLs = []SQL{{Description: "x"}} },
	} {
		d := sample("t")
		mod(&d)
		var ve *ValidationError
		if _, _, err := s.Create(d, "ana", nil); !errors.As(err, &ve) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if _, err := Decode([]byte(`{"header":{"title":"x","titel":"y"}}`)); err == nil {
		t.Error("unknown field accepted")
	}
}

func TestUpdatePatchDelete(t *testing.T) {
	s, _ := Open(t.TempDir())
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { clock = clock.Add(time.Minute); return clock }
	d, tag, _ := s.Create(sample("A"), "ana", nil)

	if _, _, err := s.Replace(d.ID, sample("B"), "bia", `"stale"`, nil); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("stale If-Match: %v", err)
	}
	r, tag2, err := s.Replace(d.ID, sample("B"), "bia", tag, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Header.Title != "B" || r.Header.Author != "ana" || r.Header.UpdatedBy != "bia" ||
		!r.Header.UpdatedAt.After(r.Header.CreatedAt) || tag2 == tag {
		t.Fatalf("replace: %+v", r.Header)
	}

	p, _, err := s.Patch(d.ID, []byte(`{"header":{"description":null,"used_for":["ops"]},"context":{"sqls":null}}`), "caio", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.Header.Title != "B" || p.Header.Description != "" || p.Header.UsedFor[0] != "ops" ||
		p.Context.SQLs != nil || p.Context.Body == "" || p.Header.UpdatedBy != "caio" {
		t.Fatalf("patch: %+v", p)
	}
	if _, _, err := s.Patch(d.ID, []byte(`{"context":{"body":null}}`), "caio", "", nil); err == nil {
		t.Fatal("patch removing the body accepted")
	}
	if _, _, err := s.Patch(d.ID, []byte(`[1]`), "caio", "", nil); err == nil {
		t.Fatal("non-object patch accepted")
	}

	if err := s.Delete(d.ID, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Get(d.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
	if err := s.Delete(d.ID, "", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	if entries, _ := os.ReadDir(s.Dir()); len(entries) != 0 {
		t.Fatalf("files left: %v", entries)
	}
}

func TestListFilters(t *testing.T) {
	s, _ := Open(t.TempDir())
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { clock = clock.Add(time.Minute); return clock }
	a, _, _ := s.Create(sample("Monthly revenue"), "ana", nil)
	other := sample("Customer churn")
	other.Context.Tables, other.Context.Schemas = []string{"crm.main.customers"}, []string{"crm.main"}
	other.Header.Description, other.Header.UsedFor = "", nil
	b, _, _ := s.Create(other, "ana", nil)
	short := sample("Short names")
	short.Context.Tables, short.Context.Schemas = []string{"orders"}, []string{"main"}
	c, _, _ := s.Create(short, "ana", nil)

	ids := func(ds []Doc) (out []string) {
		for _, d := range ds {
			out = append(out, d.ID)
		}
		return
	}
	for _, c := range []struct {
		f    Filter
		want []string
	}{
		{Filter{}, []string{c.ID, b.ID, a.ID}},
		{Filter{Table: "orders"}, []string{c.ID, a.ID}},
		{Filter{Table: "MAIN.ORDERS"}, []string{c.ID, a.ID}},
		// A name fits the other way round too: the qualified name finds a
		// document about its last parts, so a count by that name and this
		// filter agree.
		{Filter{Table: "sales.main.orders"}, []string{c.ID, a.ID}},
		{Filter{Table: "x.sales.main.orders"}, []string{c.ID, a.ID}},
		{Filter{Table: "ders"}, nil},
		{Filter{Schema: "main"}, []string{c.ID, b.ID}},
		{Filter{Schema: "crm.main"}, []string{c.ID, b.ID}},
		{Filter{Q: "CHURN"}, []string{b.ID}},
		{Filter{Q: "finance"}, []string{c.ID, a.ID}},
		// Lists match any of their names, alone or with the single form.
		{Filter{Tables: []string{"nope", "orders"}}, []string{c.ID, a.ID}},
		{Filter{Tables: []string{"nope"}}, nil},
		{Filter{Table: "nope", Tables: []string{"orders"}}, []string{c.ID, a.ID}},
		{Filter{Schemas: []string{"other", "MAIN"}}, []string{c.ID, b.ID}},
		{Filter{Tables: []string{"orders"}, Schemas: []string{"main"}}, []string{c.ID}},
	} {
		if got := ids(s.List(c.f)); strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("%+v: got %v want %v", c.f, got, c.want)
		}
	}
}

func TestReload(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	d, _, _ := s.Create(sample("A"), "ana", nil)
	path := filepath.Join(dir, d.ID+".json")
	b, _ := os.ReadFile(path)
	os.WriteFile(path, []byte(strings.Replace(string(b), `"title": "A"`, `"title": "Edited"`, 1)), 0o640)
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.Get(d.ID); got.Header.Title != "Edited" {
		t.Fatalf("title %q", got.Header.Title)
	}

	os.WriteFile(filepath.Join(dir, "BAD.json"), []byte(`{}`), 0o640)
	if err := s.Reload(); err == nil {
		t.Fatal("invalid file name accepted")
	}
	if s.Len() != 1 {
		t.Fatal("failed reload dropped documents")
	}
	if _, err := Open(dir); err == nil {
		t.Fatal("Open accepted an invalid file")
	}
}

func TestValidID(t *testing.T) {
	for id, ok := range map[string]bool{
		"0192f1c3a4b9f2e1": true, "../etc/passwd": false, "short": false, "UPPERCASE1": false, "": false,
	} {
		if ValidID(id) != ok {
			t.Errorf("ValidID(%q) = %v", id, !ok)
		}
	}
}

func TestCheck(t *testing.T) {
	s, _ := Open(t.TempDir())
	deny := errors.New("denied")
	if _, _, err := s.Create(sample("A"), "ana", func(old, next *Doc) error {
		if old != nil || next == nil || next.Header.Title != "A" || next.Header.Author != "ana" {
			t.Errorf("create check got old=%v next=%v", old, next)
		}
		return deny
	}); err != deny || s.Len() != 0 {
		t.Fatalf("denied create: %v, %d docs", err, s.Len())
	}
	if entries, _ := os.ReadDir(s.Dir()); len(entries) != 0 {
		t.Fatalf("denied create wrote %v", entries)
	}
	d, _, _ := s.Create(sample("A"), "ana", nil)
	if _, _, err := s.Patch(d.ID, []byte(`{"header":{"title":"B"}}`), "bia", "", func(old, next *Doc) error {
		if old.Header.Title != "A" || next.Header.Title != "B" {
			t.Errorf("patch check got %q -> %q", old.Header.Title, next.Header.Title)
		}
		return deny
	}); err != deny {
		t.Fatalf("denied patch: %v", err)
	}
	if err := s.Delete(d.ID, "", func(old, next *Doc) error {
		if old == nil || next != nil {
			t.Error("delete check arguments")
		}
		return deny
	}); err != deny {
		t.Fatalf("denied delete: %v", err)
	}
	if got, _, _ := s.Get(d.ID); got.Header.Title != "A" {
		t.Fatalf("denied writes changed the document: %+v", got.Header)
	}
}

func TestUpdateCheckDoesNotBlockStore(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, _, err := s.Create(sample("original"), "ana", nil)
	if err != nil {
		t.Fatal(err)
	}
	checking := make(chan struct{})
	resume := make(chan struct{})
	defer func() {
		if resume != nil {
			close(resume)
		}
	}()
	finished := make(chan error, 1)
	check := func(old, next *Doc) error {
		close(checking)
		<-resume
		return nil
	}
	go func() {
		_, _, err := s.Patch(d.ID, []byte(`{"header":{"title":"stale"}}`), "ana", "", check)
		finished <- err
	}()
	<-checking
	updated := make(chan error, 1)
	go func() {
		_, tag, err := s.Get(d.ID)
		if err == nil {
			_, _, err = s.Replace(d.ID, sample("concurrent"), "bia", tag, nil)
		}
		updated <- err
	}()
	select {
	case err := <-updated:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("store blocked while the patch was being checked")
	}
	close(resume)
	if err := <-finished; !errors.Is(err, ErrPrecondition) {
		t.Errorf("stale write: %v, want ErrPrecondition", err)
	}
	resume = nil
	if got, _, _ := s.Get(d.ID); got.Header.Title != "concurrent" {
		t.Errorf("stored title = %q, want concurrent", got.Header.Title)
	}
}

func TestStoreCount(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for title, tables := range map[string][]string{
		"a": {"orders"}, "b": {"SALES.main.orders", " orders "}, "c": {"salaries"}, "d": {"main.salaries", "nope"}, "e": nil,
		"f": {"x.sales.main.orders"}, // fits the other way round, as the filter would
	} {
		if _, _, err := s.Create(Doc{Header: Header{Title: title}, Context: Context{Tables: tables, Body: "b"}}, "u", nil); err != nil {
			t.Fatal(err)
		}
	}
	tables := []string{"sales.main.orders", "hr.main.salaries", "Sales.Main.Salaries", "logs.main.events"}
	got := s.Count(tables, nil)
	want := map[string]int{"sales.main.orders": 3, "hr.main.salaries": 2, "Sales.Main.Salaries": 2}
	if len(got) != len(want) {
		t.Fatalf("count: %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %d, want %d", k, got[k], v)
		}
	}
	// A condition narrows what counts; nothing matching leaves no keys.
	only := func(d Doc) bool { return d.Header.Title == "c" }
	if got := s.Count(tables, only); len(got) != 2 || got["hr.main.salaries"] != 1 {
		t.Errorf("filtered count: %v", got)
	}
	if got := s.Count(tables, func(Doc) bool { return false }); len(got) != 0 {
		t.Errorf("empty count: %v", got)
	}
}

// TestStoreEdges covers the store's refusals and tie-breaks: a directory
// it cannot open or load, writes it cannot apply, and documents equal in
// time or score listed by id.
func TestStoreEdges(t *testing.T) {
	if _, err := Open(""); err == nil {
		t.Error("no directory accepted")
	}
	file := filepath.Join(t.TempDir(), "file")
	os.WriteFile(file, nil, 0o600)
	if _, err := Open(file); err == nil {
		t.Error("a file as the directory accepted")
	}
	for name, content := range map[string]string{"BAD-NAME.json": "{}", "aaaaaaaa.json": "{", "bbbbbbbb.json": `{"header":{"title":""}}`} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)
		if _, err := Open(dir); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
	if os.Geteuid() != 0 {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "cccccccc.json"), []byte("{}"), 0o000)
		if _, err := Open(dir); err == nil {
			t.Error("an unreadable file loaded")
		}
	}

	s, _ := Open(t.TempDir())
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	a, _, _ := s.Create(sample("Same"), "ana", nil)
	b, _, _ := s.Create(sample("Same"), "ana", nil)
	first, second := min(a.ID, b.ID), max(a.ID, b.ID)
	if ds, tags := s.ListTagged(Filter{}); len(ds) != 2 || ds[0].ID != first || ds[1].ID != second || tags[0] == "" {
		t.Errorf("same time: %v %v", ds, tags)
	}
	if hits := s.Search("revenue", Filter{}, 10); len(hits) != 2 || hits[0].Doc.ID != first || hits[0].Score != hits[1].Score {
		t.Errorf("same score: %v", hits)
	}
	// A document with nothing to search still comes back, with no score.
	empty, _ := Open(t.TempDir())
	if _, _, err := empty.Create(Doc{Header: Header{Title: "!!!"}, Context: Context{Body: "..."}}, "ana", nil); err != nil {
		t.Fatal(err)
	}
	if hits := empty.Search("anything", Filter{}, 1); len(hits) != 1 || hits[0].Score != 0 {
		t.Errorf("no terms: %v", hits)
	}

	if _, _, err := s.Patch(a.ID, []byte("{"), "ana", "", nil); err == nil {
		t.Error("malformed patch accepted")
	}
	if _, _, err := s.Patch("nope1234", []byte("{}"), "ana", "", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("patch of an unknown id: %v", err)
	}
	if err := s.Delete(a.ID, `"stale"`, nil); !errors.Is(err, ErrPrecondition) {
		t.Errorf("delete with a stale tag: %v", err)
	}
	if os.Geteuid() != 0 {
		os.Chmod(s.Dir(), 0o500)
		t.Cleanup(func() { os.Chmod(s.Dir(), 0o700) })
		if err := s.Delete(a.ID, "", nil); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("delete in a read-only directory: %v", err)
		}
		if _, _, err := s.Get(a.ID); err != nil {
			t.Error("a document the store could not remove is gone")
		}
	}
}

func TestDecodeDiscardsSubmittedAuthorNamespace(t *testing.T) {
	d, err := Decode([]byte(`{"header":{"title":"Example","author_namespace":{"auth_method":"jwt","issuer":"https://other.example","actor":"someone"}},"context":{"body":"Content"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if d.Header.AuthorNamespace != (AuthorNamespace{}) {
		t.Fatalf("client namespace reached decoded document: %+v", d.Header.AuthorNamespace)
	}
}
