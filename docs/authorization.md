# Authorization

How the Rego policy decides each request, and the controls layered on top of it: per-role limits, per-user fairness, row filters and column masks.

## Policy input

Each statement is prepared (not executed) first, and the policy receives what
DuckDB says it does:

```json
{
  "user": "analyst", "auth_method": "basic", "issuer": "",
  "roles": ["analyst"], "sql": "...",
  "statement_type": "SELECT",
  "database": "sales",
  "tables":    ["sales.main.orders"],
  "targets":   [],
  "functions": ["range"],
  "databases": ["sales"],
  "resolved":  true
}
```

- `auth_method` identifies how the caller authenticated. `issuer` is the
  verified issuer for JWT callers and an empty string for other methods.
  Query and metadata authorization, limits, row filters, and masks all
  receive these fields. Compare `input.issuer` along with `input.user` when
  a rule distinguishes users from different providers.
- **`tables`**: base tables read, with views expanded. They come from DuckDB's own **unoptimized** logical plan, so JOIN/USING, CTEs, subqueries and views cannot slip through.
- **`targets`**: objects written, created or dropped. The engine inspects statement syntax for writes, including direct `nextval` calls in `SELECT`. Sequence advances inside a view or macro can be absent from policy input.
  - When the target cannot be determined, `resolved` is `false` and the policy should deny.
  - Formats: `secret:<name>` for secrets and `db.schema.*` for schemas.
- **`functions`**: table functions used as sources (`read_parquet`, `range`, ...). They bypass table grants, so the policy must allow them explicitly.
- **`EXPLAIN ANALYZE <stmt>`**: is authorized as `<stmt>`, because it executes the statement.
- **`hidden_remote_scans`**: scans of lake (Iceberg) tables that are not direct references in the query, for example a local view over a lake table. The tables read this way are unknown, so `resolved` is `false`.
- **External catalogs (Iceberg etc.)**: DuckDB's plan does not carry the table name for these scans. For SELECT, the tables come from the parser's AST (`json_serialize_sql`), respecting CTE scope. Any other statement that reads these catalogs (e.g. `INSERT ... SELECT`, `CREATE TABLE AS`) arrives with `resolved=false`.

`examples/policy.rego` provides a model with `admin` (everything), `analyst`
(read per database, with denied tables) and `etl` (DML on writable databases).
The per-role data lives in `examples/roles.json`, passed as a second
`--policy`. The decision rule is `data.curral.allow` by default
(`--policy-query`).

### Denying access by table name

Check both `input.tables` and `input.targets` in a table deny rule. Apply
the rule to every allow path the denial should constrain, including DDL and
metadata authorization. The example policy uses `same_object` for every
role's `deny_tables`. Its admin rule grants unrestricted access.

Use three components, `catalog.schema.table`, with double quotes around
any component that contains a literal dot. Double a literal double quote
inside a quoted component. For example, write `sales.main."year.end"` for
the table named `year.end` in the `main` schema. Compare decoded components
using DuckDB's ASCII case folding, even for quoted identifiers. The example
rule also matches old entries written with unquoted spaces or dots.

Existing local tables are generally reported in DuckDB's stored spelling.
Lake schema and table names use ASCII-folded spellings. A target being
created can reflect the proposed spelling. `curral check` warns about each
table or schema name written in the policy and data files in another spelling
than the input has. It reads names written whole, such as
`"sales.main.Orders"`, not ones that a rule builds. Review custom policies that use
string equality, set membership, or regular expressions on these fields.
Test those policies with both query inspection and the schema endpoint.
Compare the base-table names when a view is involved.

## Delegated identities and policy row filters

When a trusted service queries on someone's behalf, `input.user` is the
effective subject, `input.identity` the context the service sent and
`input.actor` the service's key, with its `attributes`. The policy can also
return `row_filters`, SQL predicates per table, in addition to masks; they are
ANDed with the file-based filters. See [execution delegation](delegation.md).

Requests of the [built-in chat agent](agent.md) arrive the same way: the
person's subject in `input.user`, `input.actor.name == "agent"` and
`input.identity` with `subject`, `kind: "user"`, `channel` (`slack` or
`telegram`) and the boolean `direct` (true in a direct message or private
chat, false in a shared channel or group). See [writing the policy for agent requests](agent.md#writing-the-policy-for-agent-requests).

## Per-role limits

With `--policy-limits-query data.curral.limits`, once the policy allows the
request, this rule can return limits for it:

```rego
limits := {"timeout": "30s", "max_rows": 10000} if "analyst" in input.roles
```

- **`timeout`:** a duration string or seconds; applies to execution.
- **`max_rows`:** cuts the response, with the trailer `X-Curral-Error: row limit reached`.
- **Global ceiling:** `--query-timeout` and `--max-rows` still apply, and the most restrictive value always wins.
- **No limits:** an undefined result means no limits.
- **Fail-closed:** if the rule fails (invalid format, conflicting values), the request is denied with 500.
- **Where they show up:** in the dry-run response and in the audit event (`limits`).
- **Ready-made example:** `examples/policy.rego` reads limits from `data.roles[role].limits`. In the example, the analyst gets 30 s, 10 thousand rows and 2 concurrent queries.

## Fairness between users

Default per-user quotas identify users by authentication method, verified
OIDC issuer and name. A delegated subject's default quota is scoped to the
delegating actor. An actor-wide quota still applies across all its subjects.
Chat-agent subjects also have quotas separate from directly authenticated
principals of the same name.

`--max-concurrency` is the instance-wide total of concurrent queries. To keep
one user from taking every slot, there are two ways to set a per-user quota:

- **In the policy**, with `max_concurrency` in the limits rule.
- **As a default**, with `--max-concurrency-per-user`, which applies when the
  policy sets nothing.
- **Per delegating actor / API key**, with `--max-concurrency-per-actor` (a
  default across all delegated identities of one key) and `max_concurrency` on
  each `api_keys:` entry in the users file. Both are enforced before entering
  the global DuckDB queue; for non-delegated keys, a policy rule cannot raise
  the limit above the key's `max_concurrency`.

```rego
limits := {"max_concurrency": 2} if "analyst" in input.roles                   # per user
limits := {"max_concurrency": 4, "concurrency_group": "role:etl"} if "etl" in input.roles  # role-wide quota
```

- **Admission** evaluates limits with the authenticated principal, empty
  source lists and no SQL, statement type or database. Limits based on the
  resolved statement are still evaluated during authorization. Put user- or
  role-wide limits in rules that can be evaluated at admission.
- **Shared groups.** With `concurrency_group`, callers share the named quota.
  For delegated queries the shared group applies after policy approval. A
  delegated listing uses the subject quota for its actor.
- **Over the quota you get 429 immediately** (`Retry-After: 1`) instead of
  waiting in the queue. Waiting would hold a global slot and a transaction,
  which is exactly what this is meant to avoid.
- **Tracking:** the refusal is audited (`decided_by: concurrency`) and counted
  in `curral_queries_throttled_total`.
- **Dry run:** shows the limits and holds the applicable quota while planning.

Measured with `--max-concurrency 4`, one user firing 12 heavy queries and
another running a simple query:

| | regular user | abusive user |
|---|---|---|
| no quota | waited 5 s and got **503** | 8 ran, 4 got 503 |
| `--max-concurrency-per-user 2` | **200 in 2 ms** | 2 ran, 10 got 429 |

## Semantic documents

With `--docs-dir`, reading `/v1/docs` requires at least one effective role.
For a delegated caller, roles are checked after identity mapping and the
key's role cap. `--docs-scope` determines which documents those callers
can read. Writes go through a separate decision, `--policy-docs-query` (default
`data.curral.docs_allow`).

If your policy does not define `data.curral.docs_allow`, built-in rules apply:

| Role | Can write |
|---|---|
| `admin` | any document |
| `docs_writer` | new documents, and changes to or deletion of its own |
| any other | nothing |

Give someone the `docs_writer` role in the users file or through OIDC, and no
Rego is needed. Defining `docs_allow` in your policy replaces the built-in rules
completely, and from then on a request no rule matches is denied. For example,
`default docs_allow := false` with no other rule makes the documents read-only.
The startup log and `curral check` say which rules are in effect. The rules are
in [docs_default.rego](../internal/policy/docs_default.rego), to copy and adapt.

A write explicitly allowed by that decision keeps its
normal response, including document content and ETags where applicable, even
if the caller has no roles. For roleless callers targeting an existing
document, the server returns the same 403 for an unknown ID, a failed
precondition, or a denied write until it can establish a policy grant.

The example grants writes to `admin` and `poet`:

```rego
docs_allow if "admin" in input.roles

docs_allow if "poet" in input.roles
```

Input:

| Field | |
|---|---|
| `action` | `create`, `update` (`PUT` and `PATCH`) or `delete` |
| `user`, `roles` | the caller |
| `doc_id` | the document id (generated on create) |
| `author_matches` | whether the caller is the author; absent on create |
| `author_name`, `author_namespace` | the stored author and their authentication method, issuer and actor; the namespace is absent on legacy documents |
| `user_namespace` | the caller's authentication method, verified issuer and actor |
| `author` | legacy name used by existing author-only rules; omitted when the caller has the same name and cannot claim authorship |
| `doc` | `{title, author, author_namespace, tables, schemas}` as the document will be saved; absent on delete |
| `current` | the same fields as the document is now; absent on create |
| `identity`, `actor` | on a [delegated write](delegation.md#semantic-documents) only: the execution context and the delegating key; on a proposal of the [chat agent](agent.md#semantic-documents) approved by a person, that person's context and the actor `agent` |

Prefer `input.author_matches` to comparing names. An author-only rule can use `docs_allow if input.author_matches`. New documents
record their author's namespace alongside the name. A namespaced author
matches only when the name and all namespace fields match. A legacy
document can match by name on a server with at most one OIDC provider. With
multiple providers, legacy documents need a non-authorship grant such as an
admin role. Existing documents remain readable, and edits preserve their
original authorship metadata. A rule for a table-scoped role must check both
versions that exist, so a writer cannot take over an out-of-scope document
by moving it into their scope.

This example limits `sales_poet` to documents with at least one fully
qualified table in the `sales` database and no schema references. Use
`--docs-validate-names strict` and catalog identifiers without literal dots.
Migrate existing short names before granting the role access to those
documents. Unscoped documents and documents with schema references require
a different grant.

```rego
docs_allow if {
    "sales_poet" in input.roles
    input.action in {"create", "update", "delete"}
    every field in {"doc", "current"} {
        sales_doc_version(field)
    }
}
sales_doc_version("current") if input.action == "create"
sales_doc_version("doc") if input.action == "delete"
sales_doc_version(field) if sales_tables_only(input[field])
sales_tables_only(doc) if {
    count(doc.schemas) == 0
    count(doc.tables) > 0
    every t in doc.tables {
        regex.match(`^sales\.[^.]+\.[^.]+$`, lower(t))
    }
}
```

## Data protection: row filters (RLS) and column masking

Beyond allowing or denying tables, curral can restrict **which rows** a user
sees and **mask sensitive columns**.

### Row filters

`--row-filters rls.yaml`, reloaded on `SIGHUP`:

```yaml
tables:
  lake.analytics.customers:         # catalog.schema.table
    rules:
      - roles: [analyst_north]
        where: "region = 'north'"
      - users: ["ana@example.com", "*@corp.example.com"]
        issuer: https://login.example.com  # optional with one provider
        where: >-
          region IN (SELECT region FROM ctl.main.acl
          WHERE usr = getvariable('curral_user')
          AND issuer = getvariable('curral_issuer'))
  sales.main.orders:
    isolate: true
    rules:
      - roles: [analyst_north]
        where: "region = 'north'"
```

- **Rule scope:** rules apply only to whoever matches them, by role or by user
  (exact or `*@domain`). Several rules for the same user are combined with `OR`.
  A rule's optional `issuer` scopes its `users` to that exact verified OIDC
  issuer. Its role selectors still apply independently. If a name matches an
  issuer-scoped rule and the caller has no applicable rule, the table returns
  zero rows. Local identities can use role selectors or unscoped user rules.
- **Multiple OIDC providers:** an unscoped user rule that matches a JWT
  caller's name returns zero rows for that caller on the table, even if a
  role rule also matches. Startup, `curral check`, and reload warn about
  unscoped rules. Duplicate a rule with explicit issuers if it should serve
  people from several providers.
- **Users who match no rule** are not filtered. Whether they may read the
  table at all is up to the policy.
- `getvariable('curral_user')` always returns the plain user name.
  `getvariable('curral_issuer')` returns the verified OIDC issuer or an empty
  string for other callers. `getvariable('curral_roles')` returns the roles.
  An ACL that keys on a name must also compare the issuer column in a
  multi-provider deployment, including in predicates that grant visibility
  when an entry is absent.
- With multiple OIDC providers, an applicable YAML or Rego filter that
  reads `curral_user` without reading `curral_issuer` yields zero rows for
  the JWT caller. A mask with the same ambiguity yields NULL. A direct
  `getvariable('curral_issuer')` read tells Curral the author checked the
  issuer, so compare it in the predicate. Computed variable names can also
  be treated as ambiguous. Startup, `curral check`, and reload warn about
  ambiguous YAML predicates. Ambiguous Rego protections give a rate-limited
  runtime warning. These checks leave non-OIDC callers and installations
  with at most one OIDC provider unchanged.
- **Validation:** rules name physical tables. Each `where` is validated
  against its table at startup, in `check` and on reload. An error can abort
  startup. On reload, a failed table check disables access to that table
  while applying the new users, policy and rules. A later reload that
  validates the table restores access under the new rules.
- **Isolation:** `isolate: true` is a per-table option for local DuckDB
  tables and defaults to false. For a caller with an applicable protection,
  curral writes the admitted rows into a temporary relation before running
  the caller's query. Masks receive only admitted rows. All stages use the
  request's connection and transaction. Several references to the same
  table share its stage. A dry run or describe binds the resulting schema
  without scanning rows.
  The setting applies to YAML and Rego row filters and to masks. An entry
  with `isolate: true` and no `rules` adds isolation for policy protections
  without granting or restricting access by itself. Startup, `curral check`
  and reload validate that isolated entries name local physical tables.
  `--row-filters-missing warn` can keep entries for local tables that have
  yet to be created.
- **ACL reads:** an operator-authored filter or mask can read a physical
  table in a subquery, including its own table or another protected table.
  Those reads use the underlying rows and values to evaluate the rule. A
  caller's separate reference to the same table still requires policy
  authorization and receives that table's own filter and masks. Unqualified
  ACL table names resolve in the server's default database and schema for
  every request. Use `catalog.schema.table` to select a different catalog
  explicitly. Views, dynamic SQL and opaque table functions are refused in
  rule subqueries. User-defined macros in rules require fully qualified
  names.

See `examples/rls.yaml`.

### Column masking

Through the policy (`--policy-masks-query data.curral.masks`):

```rego
masks := {"lake.analytics.customers": {"ssn": "last:2", "name": "redact", "birth_date": "null"}} if {
	not "pii_reader" in input.roles
}
```

- **Presets:** `null` (keeps the column type), `redact` (`'***'`),
  `last:N`, `first:N`, `email` (`a***@domain.com`) and `hash` (deterministic
  salted SHA-256 using `--mask-salt`, preserving equality for `JOIN`,
  `GROUP BY` and `COUNT(DISTINCT)`). For special cases, `{"sql": "<expression>"}`.

### How it is applied

Curral rewrites protected table references and verifies their sources in
DuckDB's syntax tree and plan. An isolated reference reads only its
temporary relation. With isolation off, the filter and mask share the
caller query's plan. DuckDB can reorder evaluation within that plan and
the caller may infer information about excluded rows from whether the
query fails. Protected DuckDB failures have a fixed public message and
HTTP 400 or Flight `INVALID_ARGUMENT` before streaming starts.
Policy input keeps DuckDB's display spelling, including physical table
names.

- **SELECT only:** a non-SELECT that reads a protected table, such as
  `INSERT ... SELECT`, `CREATE TABLE AS` or `EXPLAIN`, gets 403. Protected
  tables cannot be altered by a caller subject to their filters or masks.
  `DESCRIBE` and `SHOW` return metadata, and `SUMMARIZE` reads the protected
  rows. Curral refuses `COPY ... TO` even when external access is enabled.
- **Views:** supported local views expand to their verified sources. This
  also works on an instance with a lake attached because the view lookup
  scans only the local catalog. Views over lake tables are refused when
  DuckDB does not identify their underlying table in the plan. Query the
  physical lake table directly in that case.
- **Unsupported sources:** for a caller subject to a filter or mask, curral
  refuses `query()`, `query_table()`, opaque macros and table functions that
  cannot be checked. It also refuses protected reads using
  `TABLESAMPLE`, time travel (`AT`) or recursive CTEs, and rewrites whose
  rendered SQL cannot be verified. Ordinary statements whose sources are
  all proven unprotected run as submitted.

**Tracking:** the dry run and the audit log show `row_filters` and
`masked_columns`, a dry run of a statement that would be refused here
answers `decided_by: protection` with the reason, and rewritten queries
count in `curral_queries_rewritten_total`.

**Verification:** a differential test compares each protected query with the
same query over a copy of the table that is already filtered and masked; the
results must be identical. It runs in CI, and the `FuzzProtectDifferential`
fuzzer runs weekly.

**Cost:** curral caches bounded, immutable parser output. It verifies
catalog bindings, view definitions, rule dependencies and the final plan
for each protected request. Session variables are set when a rule uses
`getvariable()` directly or through a verified macro.

Isolation can require a full scan and copy even for a point lookup. Simple
queries with known column references can stage a narrower projection.
Queries with ambiguous references stage all columns. Filters with masks
can require a separate intermediate copy of admitted rows before masking.
Both copies consume memory and can spill to the configured temporary
directory. Keep that directory private to the gateway.
Staging shares the request's timeout and concurrency slot and obeys the
engine's memory and spill settings. The result row limit applies to
delivered rows. A stage failure ends the query. A query that stages a table and also
reads its base through another table’s rule subquery is refused. Isolation still exposes
timing, resource failures and the row counts of visible results.

### Rewrite benchmark

The local point-lookup benchmark uses warm loopback HTTP connections and
the same table, caller and allow policy for both revisions. Each figure is
the median of three runs of 600 measured requests. The DuckDB Arrow build
was enabled for both revisions.

| Protection | v0.10.0 p50, 1 client | Verified rewrite p50, 1 client | v0.10.0 req/s, 8 clients | Verified rewrite req/s, 8 clients |
|---|---:|---:|---:|---:|
| None | 2.06 ms | 1.89 ms | 968 | 1,391 |
| RLS | 3.14 ms | 5.42 ms | 1,007 | 529 |
| Mask | 3.17 ms | 5.80 ms | 977 | 449 |
| RLS and mask | 2.54 ms | 7.79 ms | 1,145 | 411 |

Curral then began to keep the macros of the local catalogs between requests,
until a statement that may change them commits, and SQL whose rewrite was already
verified. On one machine, before and after, RLS went from 8.1 to 6.2 ms with
1 client and from 410 to 515 req/s with 8. A repeated query gains the most.
Protected queries that call functions also stopped listing the attached lakes
each time.

Reproduce the measurement with
`go test -tags duckdb_arrow ./internal/server/ -run '^$' -bench '^BenchmarkProtectedHTTP$' -benchtime 600x -cpu 8 -count 3`.

### Isolation benchmark

Four million rows in a 216 MiB local DuckDB file, with ten columns including
a 96-character text column. Intel Core Ultra 7 268V, 8 logical CPUs and
30 GiB RAM. DuckDB used 4 threads, a 1 GB shared memory limit and an 8 GB spill
limit. Each case used a warm-up, then five single-client requests or two
simultaneous waves of eight. Entries give median request milliseconds, peak
DuckDB memory MiB and peak temporary storage MiB, respectively. Peaks were
sampled every 5 ms across the instance, including its cached base pages.
The full-projection case used an equivalent query through a CTE with a star.
Isolation off has no staging projection and both SQL forms use ordinary
DuckDB planning. Timings cover the engine path with a row filter and no masks. The 80%
rows use table-qualified lookups and alias-qualified aggregates.

| Admitted | Clients | Query | Off, direct | Off, CTE | On, selected columns | On, full columns |
| --- | ---: | --- | ---: | ---: | ---: | ---: |
| 1% | 1 | Point lookup | 5.92 / 1 / 0 | 7.20 / 1 / 0 | 17.60 / 213 / 0 | 23.08 / 226 / 0 |
| 1% | 1 | Grouped aggregate | 16.75 / 22 / 0 | 17.52 / 21 / 0 | 20.94 / 219 / 0 | 33.35 / 225 / 0 |
| 1% | 8 | Point lookup | 13.90 / 1 / 0 | 13.88 / 1 / 0 | 44.99 / 244 / 0 | 78.79 / 273 / 0 |
| 1% | 8 | Grouped aggregate | 38.92 / 28 / 0 | 35.30 / 29 / 0 | 44.46 / 251 / 0 | 88.42 / 261 / 0 |
| 20% | 1 | Point lookup | 7.82 / 1 / 0 | 7.54 / 1 / 0 | 36.76 / 296 / 0 | 56.24 / 354 / 0 |
| 20% | 1 | Grouped aggregate | 18.00 / 21 / 0 | 18.11 / 21 / 0 | 22.78 / 224 / 0 | 70.71 / 354 / 0 |
| 20% | 8 | Point lookup | 12.57 / 1 / 0 | 15.15 / 1 / 0 | 159.45 / 897 / 0 | 241.74 / 953 / 0 |
| 20% | 8 | Grouped aggregate | 38.00 / 28 / 0 | 37.91 / 29 / 0 | 69.38 / 264 / 0 | 287.02 / 954 / 0 |
| 80% | 1 | Qualified point lookup | 6.20 / 1 / 0 | 6.71 / 1 / 0 | 130.83 / 564 / 0 | 189.76 / 750 / 0 |
| 80% | 1 | Qualified grouped aggregate | 19.31 / 21 / 0 | 27.37 / 22 / 0 | 41.21 / 253 / 0 | 209.95 / 740 / 0 |
| 80% | 8 | Qualified point lookup | 12.39 / 1 / 0 | 13.80 / 1 / 0 | 1065.56 / 956 / 827 | 2218.76 / 955 / 1656 |
| 80% | 8 | Qualified grouped aggregate | 41.11 / 29 / 0 | 44.02 / 28 / 0 | 80.76 / 296 / 0 | 2176.69 / 973 / 1797 |

If the admission rule often matches a clustered key, physically grouping
rows by that key can let DuckDB skip unrelated row groups during the trusted
stage. This depends on the production layout and selectivity and can trade
off pruning for other filters. The stage uses only operator-authored rules.

See also: [Configuration](configuration.md) · [API](api.md) · [Authentication](authentication.md) · [Security](security.md) · [Operations](operations.md)
