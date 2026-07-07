# AI Incident Agent

A small, fully self-hosted Go service that automates the first pass of
incident investigation: it receives Alertmanager webhooks, pulls
metrics from Prometheus and logs from Loki, asks a local LLM (Ollama)
to correlate them into a root-cause summary, and posts the result to
Slack or Mattermost.

Zero third-party Go dependencies (stdlib only) and no external API
calls at runtime — everything runs inside your OpenShift cluster /
network, which matters in a banking environment where data cannot
leave the perimeter.

## How it works

```
Alertmanager --webhook--> /webhook --> dedup check (store)
                                    --> gather metrics (Prometheus)
                                    --> gather logs (Loki)
                                    --> LLM analysis (Ollama) -- or rule-based fallback if LLM is down
                                    --> post summary (Slack/Mattermost)
                                    --> record to store (powers the dashboard)
```

This replaces the "LangGraph" pipeline from the original idea with an
explicit Go state machine (`internal/orchestrator`). For an
incident-response system in a regulated environment, an explicit,
readable pipeline is easier to audit than a dynamic agent graph, and
it's just as fast.

## Management dashboard

Open `http://<service>:8080/` in a browser. It shows:

- **Live AI health indicator** — green when the LLM is reachable, red when
  the circuit breaker has opened and the agent is running on fallback
- **24h stats** — incident count, currently-firing count, average
  investigation time, % of investigations that used the fallback engine,
  and how many suggested actions are awaiting approval
- **Incident table** — every investigation, click a row for the full
  summary, metrics/log context, and an **Approve** button for any
  suggested action flagged `REQUIRES APPROVAL`

No separate database or frontend build step — the dashboard is a single
HTML file embedded directly into the Go binary (`internal/dashboard`),
backed by a small JSON-file incident store (`internal/store`) and served
from the same port as the webhook receiver.

REST API behind the dashboard (useful for wiring into Grafana too):

| Endpoint | Purpose |
|---|---|
| `GET /api/stats` | 24h summary stats (JSON) |
| `GET /api/incidents` | Last 200 investigations (JSON) |
| `GET /api/health` | LLM circuit-breaker status |
| `POST /api/incidents/{id}/approve` | Mark a suggested action approved |
| `GET /metrics` | Prometheus-format self-monitoring metrics — scrape this from your existing Prometheus to get `ai_incident_agent_llm_up`, incident counts, and fallback ratio on your own Grafana dashboards |

## What happens when the AI is unavailable

This was a deliberate design requirement, not an afterthought — Ollama
can be down, out of memory, or still loading a model, and alerts don't
wait. The agent handles this with a **circuit breaker** (`internal/llm`):
after 3 consecutive LLM failures it stops trying for 2 minutes and goes
straight to the fallback path, so a dead LLM never adds latency to
alert handling.

The fallback (`internal/fallback`) is a rule-based analyzer that still
produces a useful summary without any AI:

1. **Threshold checks** against the same Prometheus metrics the LLM
   would have seen (CPU >90%, memory >90%, disk >85%, load average,
   target down) — catches the most common resource-exhaustion causes
   outright.
2. **Log keyword surfacing** — shows the first few matching
   error/exception log lines so a human doesn't have to go dig through
   Loki manually.
3. **Runbook lookup** — a static `alertname → procedure` map
   (`internal/fallback/fallback.go`, `defaultRunbooks()`) covering common
   alert types (HighCPU, HighMemory, DiskFull, NodeDown, PodCrashLoop,
   CertExpiry, DiskIOLatency, APILatency). Add your own bank-specific
   runbooks there — this is the highest-value thing to customize, since
   most shops already have tribal-knowledge procedures for their top
   10-20 recurring alerts.

Every fallback-generated summary is honestly labeled "AI analysis
unavailable — using rule-based fallback" in both Slack/Mattermost and the
dashboard, so on-call never mistakes a heuristic guess for an AI
diagnosis. Confidence is always reported as "low" for fallback output.

**Other alternatives if you don't want to run Ollama at all:**
- Point `llm.provider` at any OpenAI-compatible endpoint (self-hosted
  vLLM, LocalAI, LM Studio's server mode, or a hosted API) — the
  `internal/llm` client already speaks the OpenAI chat-completions shape.
- Run fallback-only permanently by pointing `llm.base_url` at nothing
  reachable — the circuit breaker will open immediately and every
  alert gets the rule-based + runbook treatment. Some teams start here
  deliberately and add the LLM once runbooks are mature.

## Running locally

```bash
go build -o agent ./cmd/agent
cp config.json.example config.json
# edit config.json: point at your Prometheus/Loki/Ollama/Slack endpoints
CONFIG_PATH=config.json ./agent
```

Health check: `curl localhost:8080/healthz`

Simulate an alert:
```bash
curl -X POST localhost:8080/webhook -H 'Content-Type: application/json' -d '{
  "status": "firing",
  "alerts": [{
    "status": "firing",
    "labels": {"alertname": "HighCPU", "instance": "vm-01", "severity": "critical"},
    "annotations": {}
  }]
}'
```

## Deploying the local LLM (free, on-prem)

```bash
oc apply -f deploy/openshift/ollama.yaml
oc rsh deploy/ollama -- ollama pull llama3.1:8b
```

CPU-only inference works fine for this use case (10-30s per alert on
an 8B model). If any node in your OpenShift cluster has a GPU, add
`nvidia.com/gpu: 1` to the ollama deployment's resource limits for
much faster responses.

## Deploying the agent

```bash
oc apply -f deploy/openshift/deployment.yaml
```

Update the `ai-incident-agent-secrets` Secret with your real Slack/Mattermost
webhook URL before deploying, and adjust `config.json.example` for your
actual Prometheus endpoints (you can list one per VM-level Prometheus, or
point at a central Thanos/federated endpoint if you have one).

## Wiring up Alertmanager

Add a webhook receiver in each Alertmanager config (or the central one,
if you route all VM Alertmanagers to it):

```yaml
receivers:
  - name: 'ai-agent'
    webhook_configs:
      - url: 'http://ai-incident-agent-svc.monitoring.svc:8080/webhook'
route:
  receiver: 'ai-agent'
```

Since you run 100+ VMs each with their own Prometheus + Alertmanager,
the simplest integration is having every per-VM Alertmanager point its
webhook_config directly at the central agent service — no federation
required. The agent's Prometheus client already fans out queries across
every endpoint listed in `config.json`, so metric correlation works the
same whether you have 1 Prometheus or 100.

## Banking-environment safeguards built in

- `investigation.require_approval: true` in config — the LLM only ever
  *suggests* remediation and explicitly labels anything state-changing as
  "REQUIRES APPROVAL"; the agent never executes actions automatically.
- No outbound calls to any service outside what you configure — Ollama,
  Prometheus, Loki, and your notify webhook are the only network calls made.
- Resolved alerts get a plain notification, not an LLM call — avoids
  wasting inference cycles and avoids the LLM speculating about an
  incident that's already over.
- If the LLM call fails for any reason, the agent still notifies the
  human on-call with a rule-based summary rather than silently dropping
  the alert (fail open, not fail silent) — see the fallback section above.
- Alert dedup — a still-firing alert that Alertmanager keeps re-sending
  won't trigger a fresh LLM call every time; the store enforces a
  10-minute cooldown per alert fingerprint (`internal/store.ShouldInvestigate`).
- Suggested actions require an explicit dashboard click (or future Slack
  button) via `POST /api/incidents/{id}/approve` — nothing is ever
  auto-executed by this service.

## Recommended rollout order

1. Deploy Ollama + the agent, point one non-critical Alertmanager at it.
   Watch Slack for a week, tune the PromQL/LogQL templates in
   `internal/prometheus/client.go` and `internal/loki/client.go` for your
   actual metric/log label conventions.
2. Once the summaries are consistently useful, widen to all VM
   Alertmanagers.
3. Only after trust is established, consider wiring an "approve" button
   in Slack that calls back into a new `/actions/approve` endpoint you
   add to this service — keep every state-changing action behind that
   gate.

## Scaling note

The incident store is a single JSON file (mounted on a PVC in the
OpenShift manifest) — fine for the intended `replicas: 1` deployment.
If you ever need multiple replicas for high availability, swap
`internal/store` for a real database (Postgres is the natural choice
since you likely already run one) — the `Store` interface used by the
orchestrator and dashboard API is small enough to reimplement in an
afternoon.

## Extending

- Swap `llm.provider` to `"openai"` in config if you're later permitted
  to use a hosted model — the interface is already abstracted in
  `internal/llm/client.go`.
- Swap `notify.provider` to `"mattermost"` if Slack isn't approved for
  banking use — incoming webhook payload shape is identical, no code
  change needed, just the webhook URL.
- Add new investigation steps (e.g., a runbook lookup, a NetBox/CMDB
  query) as another `gather*` method in `internal/orchestrator/orchestrator.go`
  and fold its output into the LLM prompt.
