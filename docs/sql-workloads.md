# Reserve shared SQL gateway capacity by workload

## Configure in curral.yaml

Use this section in the [gateway profile](settings.md#gateway-and-workers).
Merge it into the existing `gateway` mapping, preserving its listener and
discovery settings. In this example three healthy workers each have
`limits.maxConcurrency: 2`. Reserve four of the six available slots.

```yaml
gateway:
  workloads:
    dashboards:
      principals: ["basic:analyst", "api_key:bi"]
      slots: 2
    etl:
      principals: ["api_key:loader"]
      slots: 1
    agents:
      principals: ["api_key:assistant"]
      slots: 1
  queue:
    perClass: 16
    perIdentity: 4
    timeout: 5s
  maxActivePerIdentity: 3
server:
  metrics: 127.0.0.1:9091
```

| Workload | Protected slots | Maximum if all surplus goes to this class |
|---|---:|---:|
| Dashboards | 2 | 4 across the two owners |
| ETL reads | 1 | 3 |
| AI clients | 1 | 3 |
| Other callers | 0 | 2 |

A slot covers one active request. Reserving two slots does not pin two
machines. With five idle slots and a dashboard already running, ETL can
take at most its own slot and both surplus slots. It cannot take the last
protected dashboard slot or the agent slot. A single principal also
obeys the active cap. A shared key used by several applications counts as
one owner. Use separate service identities to give them separate budgets.

Only read-only requests can use the gateway. Run ETL writes through a
separate writer. To isolate memory, CPU or disk spill, use
[dedicated pools](settings.md#dedicated-workers-and-quotas). The Kubernetes
chart uses those pools and manages their replica counts. The agent
workload is independent of the [standalone chat add-on](agent.md).

Run `curral check --config edge/curral.yaml` before restarting the gateway.
Inspect `curral config show --config edge/curral.yaml` if the effective slot
counts differ. Setting `CURRAL_DASHBOARD_PRINCIPAL` replaces the entire
dashboard principal list. Removing a class restores its owners to
`default` while other workload bindings remain.

## Equivalent command-line flags

Add these options to the [SQL gateway](sql-gateway.md) command. With six
healthy worker slots, this example protects two concurrent dashboard
requests, one ETL request and one agent request. All four classes, including
`default`, compete for the two remaining slots.

```sh
  --dashboard-principal basic:analyst --dashboard-principal api_key:bi \
  --dashboard-slots 2 \
  --etl-principal api_key:loader --etl-slots 1 \
  --agent-principal api_key:assistant --agent-slots 1 \
  --queue-per-class 16 --queue-per-identity 4 --queue-timeout 5s \
  --max-active-per-identity 3 --metrics-listen 127.0.0.1:9091
```

## Choose the owners

Repeat a principal flag for each authenticated Basic username or API key
name. Use the name from the users file and keep the key secret out of
configuration. Matching includes the authentication method and is case
sensitive. Each binding may appear only once across all classes. A positive
reservation requires at least one binding for that class. Zero is allowed
and gives a class access to surplus capacity only.

The gateway charges delegated requests to the authenticating API key for
both classification and identity limits. The delegated subject still matters
for authorization. Caller metadata and SQL text cannot select a class.
Unlisted owners and OIDC users enter `default`, which has no reservation.
The service and `curral check` reject unknown owners so a typo cannot leave a reservation permanently idle. Remove expired API keys from bindings.

Any workload flag, even an explicit zero, selects this mode. Omit all six
flags to keep legacy interactive and batch admission. The gateway rejects
combinations with `--interactive-principal`, `--interactive-slots`,
`--batch-slots` or dedicated pools (`--pool-worker`). Configure reservations
on the gateway only. Limits apply independently to each gateway.

## Size and monitor the pool

Idle reservations stay protected. Leave some capacity unreserved if
`default` must make progress. Slots limit concurrent requests across
queries, dry runs and metadata listings. CPU and memory remain shared.

When healthy capacity falls below the sum of reservations, the gateway
protects dashboard slots first, then ETL, then agents. In the example,
three healthy slots leave no capacity for new agent or default requests.
Running work continues and can delay restoration of a minimum. The gateway
recalculates reservations whenever worker availability changes.

Queueing is disabled by default. Set all three queue options together to
enable it. The timeout starts at request arrival. The scheduler fills
protected minima first, rotates surplus among eligible classes, and rotates
owners within each class in FIFO order per owner. The active cap and queue
limit apply across all requests from the same owner.

Check `curral_gateway_degraded` for insufficient healthy slots.
`curral_gateway_active` and `curral_gateway_queued` report counts by
`class` (`dashboard`, `etl`, `agent`, `default`). Active counts include
unconfirmed executions on unavailable workers. `curral_gateway_pool_capacity`
stays zero for shared workers. The gateway audit field `workload_class`
records the selected class.
