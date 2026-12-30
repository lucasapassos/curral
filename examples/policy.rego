# Example authorization policy for curral.
#
# input:
#   user            "analyst"
#   roles           ["analyst"]
#   sql             the statement text
#   statement_type  SELECT, INSERT, UPDATE, DELETE, CREATE, DROP, ALTER, EXPLAIN, PRAGMA, ...
#   database        catalog used for unqualified names
#   tables          ["sales.main.orders"]  every table/view base table read (resolved by DuckDB)
#   targets         ["sales.main.orders"]  objects written, created or dropped
#   functions       ["read_parquet"]       table functions used as sources (not tables!)
#   databases       catalogs touched by tables + targets
#   resolved        false when tables/targets could not be fully determined
#   hidden_remote_scans  lake (Iceberg) scans behind views/macros; tables unknown
#   actor, identity on delegated requests only; for the built-in chat agent
#                   (--agent) actor.name is "agent" and identity is
#                   {subject, kind: "user", channel: "slack" | "telegram",
#                    direct: true in a direct chat, false in a shared one}
#
# Row filters (who sees which rows) live in the --row-filters file; see
# examples/rls.yaml.
#
# data.roles comes from roles.json (pass it with another --policy flag).
package curral

import rego.v1

default allow := false

# Admins can run anything.
allow if "admin" in input.roles

# Reads and plain EXPLAIN of SELECT over readable databases.
allow if {
	safe_sources
	input.statement_type in {"SELECT", "EXPLAIN"}
	count(input.targets) == 0
}

# Data changes and EXPLAIN of those statements require writable databases.
allow if {
	safe_sources
	input.statement_type in {"INSERT", "UPDATE", "DELETE"}
	count(input.targets) > 0
	every t in input.targets { writable(t) }
}

# Conditions shared by every non-admin rule: a known role, a fully resolved
# statement, readable tables, no denied table and only allowed table functions
# (functions such as read_parquet/read_csv bypass table grants).
safe_sources if {
	some role in input.roles
	data.roles[role]
	input.resolved
	every t in input.tables { readable(t) }
	every f in input.functions { f in data.allowed_functions }
	not denied_table
}

db_of(name) := split(name, ".")[0]

grants(kind, db) if {
	some role in input.roles
	some granted in data.roles[role][kind]
	granted in {db, "*"}
}

readable(table) if grants("read", db_of(table))

readable(table) if writable(table)

writable(table) if grants("write", db_of(table))

denied_table if {
	some t in array.concat(input.tables, input.targets)
	some role in input.roles
	some denied in data.roles[role].deny_tables
	same_object(t, denied)
}

# DuckDB folds ASCII letters in quoted and unquoted identifiers alike.
fold_name(name) := strings.replace_n({upper: lower(upper) |
	some upper in split("ABCDEFGHIJKLMNOPQRSTUVWXYZ", "")
}, name)

name_parts(name) := [part |
	raw := regex.find_n(`"(?:[^"]|"")*"|[^."]+`, name, -1)
	count(raw) == 3
	concat(".", raw) == name
	some component in raw
	part := unquote_name(component)
]

unquote_name(part) := replace(substring(part, 1, count(part) - 2), `""`, `"`) if startswith(part, `"`)

unquote_name(part) := part if not startswith(part, `"`)

same_object(name, configured) if fold_name(name) == fold_name(configured)

same_object(name, configured) if {
	actual := name_parts(fold_name(name))
	expected := name_parts(fold_name(configured))
	count(actual) == 3
	actual == expected
}

# Older listings displayed identifiers without quotes, even around dots.
same_object(name, configured) if {
	actual := name_parts(fold_name(name))
	count(actual) == 3
	concat(".", actual) == fold_name(configured)
}

# Optional per-request limits, enabled with --policy-limits-query data.curral.limits.
# Evaluated only after allow; an undefined result means no limits. The global
# --query-timeout and --max-rows still cap everything.
#   timeout, max_rows: this request
#   max_concurrency:   queries this user may run at once (over it: 429);
#                      add "concurrency_group": "role:analyst" to share one
#                      quota among every analyst instead
# When a user has several roles with limits, the strictest value of each field wins.
role_limits := [data.roles[r].limits | some r in input.roles; data.roles[r].limits]

limits := object.union_n([l |
	some l in [limit_timeout, limit_max_rows, limit_max_concurrency, limit_concurrency_group]
]) if {
	not "admin" in input.roles
	count(role_limits) > 0
}

default limit_timeout := {}

limit_timeout := {"timeout": min(ts) / 1000000000} if {
	ts := [ns |
		some l in role_limits
		l.timeout
		ns := duration_ns(l.timeout)
	]
	count(ts) > 0
}

default limit_max_rows := {}

limit_max_rows := {"max_rows": min(rs)} if {
	rs := [l.max_rows | some l in role_limits; l.max_rows > 0]
	count(rs) > 0
}

default limit_max_concurrency := {}

limit_max_concurrency := {"max_concurrency": min(cs)} if {
	cs := [l.max_concurrency | some l in role_limits; l.max_concurrency > 0]
	count(cs) > 0
}

default limit_concurrency_group := {}

limit_concurrency_group := {"concurrency_group": g} if {
	gs := {l.concurrency_group | some l in role_limits; l.concurrency_group != ""}
	count(gs) == 1
	some g in gs
}

duration_ns(v) := time.parse_duration_ns(v) if is_string(v)
duration_ns(v) := v * 1000000000 if is_number(v)

# Optional column masks, enabled with --policy-masks-query data.curral.masks:
# {table: {column: mask}}, with mask "null", "redact", "last:N" or {"sql": "..."}.
# Masked values are computed before the user's query sees the table, so it
# cannot filter, join or group on the real values.
masks := data.masks if {
	not "admin" in input.roles
	not "pii_reader" in input.roles
}

# Optional semantic documents (/v1/docs, served with --docs-dir), enabled
# with --policy-docs-query data.curral.docs_allow. Every authenticated user
# can read them; this decides who writes. Without any docs_allow rule here,
# built-in ones apply: admin writes any document, docs_writer its own. With one,
# undefined means deny.
#   action   create, update or delete
#   user, roles
#   doc_id   the document id (generated by the server on create)
#   author_matches  whether the caller is the stored author (update, delete)
#   author_name, author_namespace  stored authorship; namespace absent for legacy docs
#   user_namespace  authentication method, issuer and actor of the caller
#   doc      {title, author, author_namespace, tables, schemas} as it will be saved (create, update)
#   identity, actor  on a delegated write only (a key with docs_write), or on
#            a chat agent proposal approved by a person (actor.name "agent",
#            identity of the approver)
#   current  the same fields as the document is now (update, delete)
# Author-only example: docs_allow if input.author_matches
# Table-scoped example (use --docs-validate-names strict and catalog
# identifiers without literal dots). Both versions that exist must name
# only fully qualified sales tables and have no schema-level scope.
#   docs_allow if {
#       "sales_poet" in input.roles
#       input.action in {"create", "update", "delete"}
#       every field in {"doc", "current"} {
#           sales_doc_version(field)
#       }
#   }
#   sales_doc_version("current") if input.action == "create"
#   sales_doc_version("doc") if input.action == "delete"
#   sales_doc_version(field) if sales_tables_only(input[field])
#   sales_tables_only(doc) if {
#       count(doc.schemas) == 0
#       count(doc.tables) > 0
#       every t in doc.tables {
#           regex.match(`^sales\.[^.]+\.[^.]+$`, lower(t))
#       }
#   }
# The rules below also let admins and poets approve the chat agent's
# proposals. To let poets approve them from Slack only, replace the poet rule
# with:
#   docs_allow if {
#       input.actor.name == "agent"
#       input.identity.channel == "slack"
#       "poet" in input.roles
#   }
#   docs_allow if {
#       not input.actor
#       "poet" in input.roles
#   }
docs_allow if "admin" in input.roles

docs_allow if "poet" in input.roles
