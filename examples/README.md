# Configuration examples

Use [the installation guide](../docs/settings.md) to generate a complete
directory. The [init templates](init/README.md) are embedded in the binary.
Curral assembles shared inputs, creates a new credential when needed and
writes each file privately. Copying an individual template skips those steps.

| Goal | Profile or file |
|---|---|
| Run on one machine | [Standalone](init/standalone/curral.yaml) |
| Manage service settings and workload reservations | [Gateway](init/gateway/curral.yaml) and [inventory](init/gateway/cluster/workers.json) |
| Add a worker manually | [Worker](init/worker/curral.yaml) and [membership guide](../deploy/cluster/MANUAL.md) |
| Configure a Kubernetes deployment | [Helm overrides](init/kubernetes/values.yaml) and [per-service settings](init/kubernetes/config/) |
| Enable optional features | [Semantic documents](init/standalone/addons/documents.yaml) and [agent](init/standalone/addons/agent.yaml) |
| Define reader access | [Rego and role data](init/shared/policies/) |
| Bind a trusted role to an isolated pool | [Pool routing rule](../deploy/cluster/pools.rego) |
| Validate a file in an editor | [Schemas](../schemas/) |

## Existing standalone integrations

These examples retain their original paths for Docker mounts and existing
automation. Example credentials in the repository are public and suitable
only for local demos.

- Combine [the two-database catalog](catalog.yaml), [users](users.yaml),
  [authorization policy](policy.rego) and [role data](roles.json). Optionally
  add [row filters](rls.yaml). See [the flags example](../docs/configuration.md#running-the-server).
- For Cloudflare R2 use [the Iceberg catalog](catalog.r2.yaml),
  [R2 roles](roles.r2.json) and the [environment template](r2.env.example)
  with [Docker Compose](../deploy/README.md). These remote catalogs run in standalone.
- The [annotated agent file](agent.yaml) covers both Slack and Telegram.
  Review relative directories and token references before using it.
