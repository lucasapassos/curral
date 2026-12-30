# Editor schemas

Use an editor with YAML and JSON Schema support. Associate a file name with
the corresponding schema from the **same Curral checkout**. In a generated
service directory saved next to the repository, a YAML language server
directive at the top of `curral.yaml` can point at the local copy.

```yaml
# yaml-language-server: $schema=../curral/schemas/curral.schema.json
version: 1
mode: serve
```

Adjust the relative path to your directory. For example, an add-on under
`addons/` needs one extra parent directory. Use editor associations for JSON
files to keep runtime inventories free of extra keys.

| File | Schema | Source of meaning |
|---|---|---|
| `curral.yaml`, Helm `gateway.yaml` and `worker.yaml` | [curral.schema.json](curral.schema.json) | [Service fields by command](../docs/settings-reference.md) |
| `catalog.yaml` | [catalog.schema.json](catalog.schema.json) | [Catalogs](../docs/configuration.md#catalog) |
| `users.yaml` | [users.schema.json](users.schema.json) | [Credentials and identities](../docs/authentication.md) |
| `cluster/workers.json` | [workers.schema.json](workers.schema.json) | [Inventory updates](../docs/sql-gateway.md#change-workers-without-restarting-the-gateway) |
| `addons/documents.yaml` | [documents.schema.json](documents.schema.json) | [Semantic documents](../docs/documents.md) |
| `addons/agent.yaml` | [agent.schema.json](agent.schema.json) | [Built-in agent](../docs/agent.md#the-agent-file) |
| Helm values after merging defaults | [values.schema.json](../charts/curral/values.schema.json) | [Helm chart](../charts/curral/README.md) |

Set `mode` early so the editor can narrow the service fields. The schema
allows partial service files because CLI and environment overrides can
supply required settings. Run `curral check --config PATH` for combined
limits, referenced files, catalog checks and policy compilation. Use
`helm lint charts/curral -f PATH` for Helm overrides.

## Maintenance

Export the current service schema with `curral config schema`.
When the CLI changes, edit the field mapping in
[`settings_fields.go`](../cmd/curral/settings_fields.go). Regenerate the
service and semantic documents schemas and the Markdown field reference
with `UPDATE_CURRAL_REFERENCE=1 go test ./cmd/curral -run TestSettingsReference`.
The regular suite checks the committed copies for drift. CI also exercises
all four profiles with [the local smoke driver](../tools/config_smoke.py).
