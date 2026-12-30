package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/policy"
	"github.com/lucasapassos/curral/internal/rls"
)

var errMetadataPolicy = errors.New("policy evaluation failed")

// reserveListing runs after the catalog is loaded. A cold or unavailable
// catalog can block callers, but must not fill the audit queue.
func (s *Server) reserveListing(ev *audit.Event) (*audit.Reservation, error) {
	if s.Audit == nil || ev == nil {
		return nil, nil
	}
	r, err := s.Audit.Reserve(time.Second)
	if err != nil {
		s.Log.Error("listing refused: audit unavailable", "request_id", ev.RequestID, "err", err)
	}
	return r, err
}

func (s *Server) visibleDatabases(ctx context.Context, pol *policy.Policy, p *auth.Principal, database string) ([]engine.DatabaseInfo, error) {
	hasTables := map[string]bool{}
	readableDBs := map[string]bool{}
	_, err := s.Engine.Schema(ctx, engine.SchemaFilter{Database: database}, func(ctx context.Context, t engine.TableSchema, i engine.Inspection) (bool, error) {
		dbKey := strings.ToLower(t.Database)
		hasTables[dbKey] = true
		if t.Unavailable || readableDBs[dbKey] {
			return false, nil
		}
		input := schemaPolicyInput(p, t, i)
		ok, err := pol.Allow(ctx, input)
		if err == nil && ok {
			if _, perr := s.protections(ctx, pol, input, i, p, nil); errors.Is(perr, engine.ErrForbidden) {
				return false, nil
			} else if perr != nil {
				err = perr
			}
		}
		if err != nil {
			return false, fmt.Errorf("%w: %w", errMetadataPolicy, err)
		}
		if ok {
			readableDBs[dbKey] = true
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	dbs, err := s.filterVisibleDatabases(ctx, pol, p, hasTables, readableDBs, database)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errMetadataPolicy, err)
	}
	return dbs, nil
}

// checkQueryDatabase applies the listing visibility rule to every explicit
// catalog selector, including those carried in Flight cookies and handles.
//
// Clients such as DBeaver select a catalog on every query, so this does not
// walk the catalog each time: a positive answer is remembered for a while. If
// the catalog cannot be loaded, the policy alone answers, as it does for an
// empty database: one lake being down must not stop queries on the others.
func (s *Server) checkQueryDatabase(ctx context.Context, pol *policy.Policy, p *auth.Principal, database string) error {
	i := slices.IndexFunc(s.Engine.Databases(), func(d engine.DatabaseInfo) bool { return strings.EqualFold(d.Name, database) })
	if i < 0 {
		return fmt.Errorf("%w: unknown database %q", engine.ErrForbidden, database)
	}
	db := s.Engine.Databases()[i]
	key := visibleKey(p, db.Name)
	rules := s.configFor(ctx).rules
	if s.visible.has(pol, rules, key) {
		return nil
	}
	dbs, err := s.visibleDatabases(ctx, pol, p, db.Name)
	ok, known := len(dbs) != 0, err == nil
	if err != nil && ctx.Err() == nil && !errors.Is(err, errMetadataPolicy) {
		s.Log.Warn("catalog unavailable: database visibility decided by policy alone", "database", db.Name, "err", s.queryLogError(err))
		if ok, err = s.canAccessEmptyDB(ctx, pol, p, db); err != nil {
			err = fmt.Errorf("%w: %w", errMetadataPolicy, err)
		}
	}
	switch {
	case errors.Is(err, errMetadataPolicy):
		return fmt.Errorf("%w: database %q visibility: %w", engine.ErrForbidden, database, err)
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		return err
	case !ok:
		return fmt.Errorf("%w: database %q is hidden by policy", engine.ErrForbidden, database)
	}
	if known {
		s.visible.add(pol, rules, key)
	}
	return nil
}

// visibleDBs remembers which databases callers were found to see. Entries
// belong to one version of the policy and row filters and expire, since
// visibility also depends on which tables exist.
type visibleDBs struct {
	mu    sync.Mutex
	pol   *policy.Policy
	rules *rls.Rules
	until map[string]time.Time
}

const (
	visibleTTL = 5 * time.Minute
	visibleMax = 10_000
)

func visibleKey(p *auth.Principal, database string) string {
	key, _ := json.Marshal([]any{p.IdentityKey(), p.Roles, p.RolesBeforeCeiling, p.Actor, p.Attributes, p.AllowedRoles, p.Identity, p.Caller, database})
	return string(key)
}

func (v *visibleDBs) has(pol *policy.Policy, rules *rls.Rules, key string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.pol == pol && v.rules == rules && time.Now().Before(v.until[key])
}

func (v *visibleDBs) add(pol *policy.Policy, rules *rls.Rules, key string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.pol != pol || v.rules != rules || len(v.until) >= visibleMax {
		v.pol, v.rules, v.until = pol, rules, map[string]time.Time{}
	}
	v.until[key] = time.Now().Add(visibleTTL)
}

func (s *Server) dryRunInspection(ctx context.Context, pol *policy.Policy, p *auth.Principal, selected string, run queryRun, named engine.NamedSources) engine.Inspection {
	insp := run.insp
	allowed := run.allowed && !errors.Is(run.err, engine.ErrForbidden)
	if run.allowed && !delegated(p) && slices.Contains(p.Roles, "admin") {
		return insp
	}
	if !allowed {
		insp = engine.Inspection{StatementType: insp.StatementType}
	} else {
		insp = s.visibleDryRunSources(ctx, pol, p, insp, named)
		if selected != "" || slices.Contains(insp.Databases, insp.Database) {
			return insp
		}
	}
	// Qualify one-part names only when the default catalog is itself
	// visible. Do not use successful binding to decide which names to show.
	database := run.insp.Database
	var dbs []engine.DatabaseInfo
	if database != "" {
		dbs, _ = s.visibleDatabases(ctx, pol, p, database)
	}
	var prefix string
	if len(dbs) != 0 {
		insp.Database = dbs[0].Name
		prefix = dbs[0].Name + "." + dbs[0].Schema + "."
	} else {
		insp.Database = ""
	}
	if !allowed {
		format := func(names [][]string) []string {
			var out []string
			for _, name := range names {
				display := strings.Join(name, ".")
				if len(name) == 1 {
					display = prefix + display
				}
				out = append(out, display)
			}
			slices.Sort(out)
			return slices.Compact(out)
		}
		insp.Tables, insp.Targets, insp.Functions = format(named.Tables), format(named.Targets), named.Functions
	}
	return insp
}

// A policy may allow a view in a specific statement while denying direct
// reads of its sources. Check each expanded source using the listing input
// before exposing its name in a dry run.
func (s *Server) visibleDryRunSources(ctx context.Context, pol *policy.Policy, p *auth.Principal, insp engine.Inspection, named engine.NamedSources) engine.Inspection {
	out := insp
	out.Tables, out.Functions, out.Databases = nil, nil, nil
	for _, table := range insp.Tables {
		if !slices.Contains(insp.Targets, table) {
			parts := strings.SplitN(table, ".", 3)
			if len(parts) != 3 {
				continue
			}
			t := engine.TableSchema{Database: parts[0], Schema: parts[1], Name: parts[2]}
			i := engine.Inspection{
				StatementType: "SELECT", Database: t.Database, Tables: []string{table},
				Targets: []string{}, Functions: []string{}, Databases: []string{t.Database}, Resolved: true,
			}
			input := schemaPolicyInput(p, t, i)
			ok, err := pol.Allow(ctx, input)
			if err != nil || !ok {
				continue
			}
			if _, err := s.protections(ctx, pol, input, i, p, nil); err != nil {
				continue
			}
		}
		out.Tables = append(out.Tables, table)
	}
	for _, fn := range insp.Functions {
		if slices.Contains(named.Functions, fn) {
			out.Functions = append(out.Functions, fn)
		}
	}
	for _, table := range append(slices.Clone(out.Tables), out.Targets...) {
		db, _, qualified := strings.Cut(table, ".")
		if qualified && !slices.Contains(out.Databases, db) {
			out.Databases = append(out.Databases, db)
		}
	}
	slices.Sort(out.Databases)
	return out
}

func dryRunProtectionSummary(protect map[string]engine.Protection, insp engine.Inspection) ([]string, map[string][]string) {
	named := make(map[string]engine.Protection)
	for _, table := range append(slices.Clone(insp.Tables), insp.Targets...) {
		if prot, ok := protect[table]; ok {
			named[table] = prot
		}
	}
	return protectionSummary(named)
}
