# Semantic documents add-on

Use semantic documents to record how to interpret a table, which business
definition applies and which SQL answers a recurring question. People and
AI clients can discover the same material over `/v1/docs`. The standalone
service can run the store with or without the [chat agent](agent.md).

## Enable the store

Generate a private starter with `curral init --dir analytics`. Edit the
existing block in `analytics/curral.yaml`. Preserve any sibling agent settings.

```yaml
addons:
  documents:
    enabled: true
    config: addons/documents.yaml
```

The add-on settings and the document content have separate lifecycles.
For example, this `analytics/addons/documents.yaml` enables schema-aware
reads, validates incoming writes and limits the size of the store.

```yaml
version: 1
dir: ../documents
scope: schema
writeQuery: data.curral.docs_allow
validateNames: strict
validateSQL: warn
sqlValidationTimeout: 30s
maxCount: 10000
maxBytes: 268435456
maxSQLs: 50
searchMaxQuestionBytes: 4096
searchShortlist: 20
```

Here `dir` resolves to `analytics/documents/`. Curral creates it on first
open. Use a private, persistent writable directory and keep configuration
files outside it. The store reads one JSON file per document. Back up the
directory including its hidden `.table-history` file. Keep one writer for
the store. Restore content and history together.

See the [complete reference](settings-reference.md#documentsyaml) and
[editor schema](../schemas/documents.schema.json). An enabled add-on needs
a config path. With `enabled: false`, Curral ignores that file. CLI
`--docs-dir` and `CURRAL_DOCS_DIR` can still enable the feature independently.
Remove those overrides before disabling it in YAML.

## Verify a deployment

```sh
cd analytics
curral check --config curral.yaml
curral serve --config curral.yaml
# In a second terminal, enter the reader password at the prompt
curl --fail --user reader http://127.0.0.1:8080/v1/docs
```

A fresh store returns an empty listing. The generated policy denies document
writes. To allow maintained content, design and test a
[document write decision](authorization.md#semantic-documents) before
assigning author roles. Ensure a decision covers the requested operation,
target and identity. The default query is `data.curral.docs_allow`. If it is
absent, the built-in rules permit admins to manage all documents and
`docs_writer` to manage its own. A defined deny rule remains authoritative.

A useful [document request body](api.md#semantic-documents-v1docs) is

```json
{
  "header": {"title": "Orders", "description": "Order amounts before aggregation"},
  "context": {
    "tables": ["sales.main.orders"],
    "body": "One row represents an order. The demo amount is an integer.",
    "sqls": [{"sql": "SELECT id, amount FROM sales.main.orders ORDER BY id"}]
  }
}
```

Use the API to write content so that authorization, validation, audit and
concurrent edit checks apply. Keep credentials and personal data out of
documents, prompts and example queries.

## Visibility and validation

- `scope: all` is the default. Every authenticated caller with an effective
  role can read every document. With `schema`, visibility of scoped documents
  follows the caller's schema listing. At least one referenced table must be
  readable. For schema-only references at least one table there must be
  readable. Unscoped content stays broadly visible. Separate notes that have
  different audiences. Scope does not redact individual paragraphs.
- `validateNames` and `validateSQL` default to `"off"`. Use `warn` during
  migration and `strict` to refuse invalid writes. Name checks resolve
  tables and schemas. A writer may learn whether an object exists. SQL
  checks prepare examples without executing them. A valid example still
  requires normal SQL permission at execution.
- The batch deadline covers the SQL examples in a write. A zero
  `sqlValidationTimeout` removes that deadline. Query deadlines still apply.
  Zero count, byte or SQL limits remove the respective bounds.
- `curral check` checks stored SQL according to `validateSQL`. SIGHUP reloads
  document content. Restart after changing `documents.yaml`, the reference
  to the file or the enabled switch.

## Search and optional external reranking

Search runs locally with BM25 by default. Setting `CURRAL_JEV_KEY` allows
Curral to send questions and candidate content to TypeSafe for Jev ranking.
Review data-sharing permissions before enabling it. Keep the key outside
YAML. Add this optional block to `documents.yaml` to tune the defaults.

```yaml
jev:
  threshold: 0.7
  floor: 0.2
  timeout: 5s
  maxDocumentBytes: 16384
```

`searchShortlist` limits the initial candidates subject to the request's
limit. Results below the normal threshold can be returned as weak matches
above the floor. A timeout keeps unjudged candidates in their local order.
See [the search API](api.md) for the response fields. For chat-assisted
changes, review the separate [approval workflow](agent.md#semantic-documents).
