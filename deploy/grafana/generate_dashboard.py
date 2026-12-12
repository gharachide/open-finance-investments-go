#!/usr/bin/env python3
"""Gera o dashboard do Grafana como código: python3 deploy/grafana/generate_dashboard.py

Adaptação do dashboard do projeto Kotlin para as métricas do serviço Go (client_golang):
  - mesmos nomes ofci_* e mock_fapi_rejections_total (os painéis de negócio são os mesmos);
  - http_server_requests_seconds tem o rótulo `route` (padrão do ServeMux, ex.: /api/v1/consents/{id}) no lugar de
    `uri`, e não tem `application`/`outcome` do Micrometer;
  - ofci_consent_step_seconds e ofci_aggregation_step_seconds (Observation API) não existem: as etapas saem da
    latência por rota HTTP e por API da transmissora;
  - JVM/Hikari viram runtime Go (go_*, process_*) e ofci_db_pool_* (pgxpool, lido sem consultar o banco);
  - painéis novos: renovação de token com lock distribuído e cold starts (escala a zero);
  - exemplars (trace_id) nos painéis de latência HTTP e da transmissora, como no Kotlin;
  - datasources são variáveis (${ds_prom}, ${ds_tempo}) para importar no Grafana Cloud sem editar o JSON;
  - Pix Automático e logs do Loki saíram (fora do escopo / logs ficam no stdout da plataforma).

O JSON gerado (ofci-investments-go.json) é versionado. tests: internal/bootstrap confere que toda métrica e
todo rótulo usados aqui existem no /metrics real do serviço.
"""
import json
import pathlib

P = {"type": "prometheus", "uid": "${ds_prom}"}

# Paleta alinhada à imagem do post (decision record): fundo escuro, dourado como acento, marfim para valores
# saudáveis; âmbar e vermelho só para o que pede ação. Séries múltiplas usam tons do dourado ("shades").
GOLD, IVORY, MUTED, AMBER, RED = "#d4a853", "#ece8df", "#8a8478", "#e0a040", "#e06c5a"
SHADES = {"mode": "shades", "fixedColor": GOLD}
OK_ONLY = [{"color": IVORY, "value": None}]
T = {"type": "tempo", "uid": "${ds_tempo}"}
panels, pid, y = [], [0], [0]


def nid():
    pid[0] += 1
    return pid[0]


def row(title):
    panels.append({"type": "row", "title": title, "id": nid(), "collapsed": False,
                   "gridPos": {"h": 1, "w": 24, "x": 0, "y": y[0]}, "panels": []})
    y[0] += 1


def tgt(expr, legend="", ref="A", instant=False, exemplar=False):
    t = {"datasource": P, "expr": expr, "legendFormat": legend, "refId": ref, "range": not instant, "instant": instant}
    if exemplar:
        # pontos clicáveis com trace_id (OpenMetrics); o datasource Prometheus liga trace_id ao Tempo
        t["exemplar"] = True
    return t


def panel(kind, title, targets, x, w, h, desc="", unit=None, extra=None, ds=P):
    p = {"type": kind, "title": title, "id": nid(), "datasource": ds, "description": desc,
         "gridPos": {"h": h, "w": w, "x": x, "y": y[0]}, "targets": targets,
         "fieldConfig": {"defaults": {}, "overrides": []}, "options": {}}
    if unit:
        p["fieldConfig"]["defaults"]["unit"] = unit
    for k, v in (extra or {}).items():
        if k == "defaults":
            p["fieldConfig"]["defaults"].update(v)
        elif k == "options":
            p["options"].update(v)
        else:
            p[k] = v
    panels.append(p)
    return p


def stat(title, expr, x, w, unit=None, desc="", thresholds=None, decimals=None):
    # colorMode "value": o número muda de cor só quando cruza um limite; sem blocos coloridos chamando atenção
    d = {"color": {"mode": "thresholds"},
         "thresholds": {"mode": "absolute", "steps": thresholds or OK_ONLY}}
    if decimals is not None:
        d["decimals"] = decimals
    panel("stat", title, [tgt(expr, instant=True)], x, w, 4, desc, unit,
          {"defaults": d, "options": {"colorMode": "value", "graphMode": "none", "textMode": "value", "justifyMode": "center",
                                      "reduceOptions": {"calcs": ["lastNotNull"]}}})


def ts(title, targets, x, w, h=8, unit=None, desc="", stack=False):
    d = {"color": SHADES, "custom": {"lineWidth": 2, "fillOpacity": 25 if stack else 10, "gradientMode": "opacity",
                                      "showPoints": "never", "axisBorderShow": False,
                                      "stacking": {"mode": "normal" if stack else "none"}}}
    if unit is None:
        d["decimals"] = 0  # contagens: increase() extrapolado não deve aparecer como 1,05
    # intervalo mínimo de 1 min: o mesmo do scrape do Grafana Cloud, e as curvas não viram serrilhado com scrape curto
    panel("timeseries", title, targets, x, w, h, desc, unit,
          {"defaults": d, "interval": "1m", "options": {"legend": {"displayMode": "table", "placement": "right", "calcs": ["lastNotNull", "max"]},
                                      "tooltip": {"mode": "multi", "sort": "desc"}}})


def bars(title, targets, x, w, h, desc="", mode="basic"):
    # increase() extrapola e devolve contagens fracionárias (1,05): as consultas usam round() e a exibição, 0 casas
    panel("bargauge", title, targets, x, w, h, desc,
          extra={"defaults": {"decimals": 0, "min": 0, "color": {"mode": "fixed", "fixedColor": GOLD}}, "options": {"orientation": "horizontal", "displayMode": mode, "showUnfilled": True,
                             "reduceOptions": {"calcs": ["lastNotNull"]}}})


def pie(title, targets, x, w, h, desc=""):
    panel("piechart", title, targets, x, w, h, desc,
          extra={"defaults": {"decimals": 0, "color": SHADES}, "options": {"pieType": "donut", "legend": {"displayMode": "table", "placement": "right", "values": ["value"]},
                             "reduceOptions": {"calcs": ["lastNotNull"]}}})


def nl(h):
    y[0] += h


TR = "ofci_consent_transitions_total"
IC = "ofci_investments_consolidations_total"
HTTP = "http_server_requests_seconds"
API = 'route=~"/api/.*|/internal/.*"'

# ---------------------------------------------------------------- Investments
row("Investments · consolidated portfolio")
stat("Portfolios served",
     f'sum(increase({IC}{{outcome=~"complete|partial"}}[$__range])) / clamp_min(sum(increase({IC}{{outcome=~"complete|partial|failed"}}[$__range])), 1)',
     0, 6, "percentunit", "Consolidations that returned a portfolio: complete, or partial and flagged as such. Failed = no institution answered.",
     [{"color": RED, "value": None}, {"color": AMBER, "value": 0.95}, {"color": IVORY, "value": 0.99}], 1)
stat("Partial, flagged to the user", f'round(sum(increase({IC}{{outcome="partial"}}[$__range]))) or vector(0)', 6, 6,
     desc="An institution was down or the consent had ended there: the portfolio says what is missing instead of failing.",
     decimals=0)
stat("FGC limit findings", 'round(sum(increase(ofci_investments_alerts_total{kind="FGC_LIMIT_EXCEEDED"}[$__range]))) or vector(0)', 12, 6,
     desc="A business finding, not an incident: the same issuer, summed across banks, is above the R$ 250k guarantee. "
          "Only consolidation shows it.",
     thresholds=[{"color": GOLD, "value": None}], decimals=0)
stat("Consolidation p95",
     f'histogram_quantile(0.95, sum by (le) (rate({HTTP}_bucket{{route="/api/v1/investments/portfolio"}}[$__range])))',
     18, 6, "s", "GET /api/v1/investments/portfolio end to end: every institution in parallel, 5 APIs each.")
nl(4)
ts("Consolidations by outcome", [tgt(f'sum by (outcome) (increase({IC}[$__rate_interval]))', "{{outcome}}")], 0, 8, stack=True,
   desc="complete · partial (an institution unavailable or with an ended consent) · empty (no investments consent).")
ts("Status by institution", [tgt('sum by (institution, status) (increase(ofci_investments_sources_total[$__rate_interval]))',
                                 "{{institution}} · {{status}}")], 8, 8, stack=True,
   desc="UNAVAILABLE = API down; CONSENT_ENDED = the user revoked at the bank and the service found out on the 401.")
ts("Findings by type", [tgt('sum by (kind, severity) (increase(ofci_investments_alerts_total[$__rate_interval]))', "{{kind}} ({{severity}})")],
   16, 8, stack=True, desc="FGC above the limit, issuer concentration, upcoming maturities and positions at a loss.")
nl(8)
ts("Investments APIs · p95 latency", [
    tgt('histogram_quantile(0.95, sum by (le, api) (rate(ofci_transmitter_calls_seconds_bucket{api=~".*-incomes:.*|funds:.*|treasure-titles:.*"}[$__rate_interval])))',
        "{{api}}", exemplar=True),
], 0, 24, unit="s", desc="List, detail and balance for each of the five APIs, per call (mTLS). The points (exemplars) open the trace in Tempo.")
nl(8)

# ---------------------------------------------------------------- consent
row("Data consent · Consents API v3")
stat("Active consents", 'sum(ofci_consents{status="AUTHORISED"}) or vector(0)', 0, 4,
     desc="Read from Postgres on every scrape: only with OFCI_DB_GAUGES=true (keep it off with a serverless database).")
stat("Conversion",
     f'sum(increase({TR}{{event="AUTHORISED"}}[$__range])) / clamp_min(sum(increase({TR}{{event="REQUESTED"}}[$__range])), 1)',
     4, 5, "percentunit",
     "Authorised ÷ started. Drops when the bank's screen has a problem or the permissions request scares the user.",
     [{"color": RED, "value": None}, {"color": AMBER, "value": 0.5}, {"color": IVORY, "value": 0.7}], 1)
stat("Time to authorise (p50)",
     'histogram_quantile(0.5, sum by (le) (rate(ofci_consent_time_to_authorise_seconds_bucket[$__range])))', 9, 5, "s",
     "From POST /consents until the user returns from the bank with the code. Measures redirect-journey friction.")
stat("Revoked in the bank's app",
     f'round(sum(increase({TR}{{event="REVOKED_AT_TRANSMITTER"}}[$__range]))) or vector(0)', 14, 5,
     desc="Revocations the user made outside the service, detected by the lifecycle job or by a read that got a 401.", decimals=0)
stat("Attacks blocked (mTLS/FAPI)", 'round(sum(increase(mock_fapi_rejections_total[$__range]))) or vector(0)', 19, 5,
     desc="Refusals by the simulated bank: token used with another certificate, invalid PKCE, invalid client assertion. "
          "Each one is a control working.",
     thresholds=[{"color": GOLD, "value": None}], decimals=0)
nl(4)
bars("Funnel", [
    tgt(f'round(sum(increase({TR}{{event="REQUESTED"}}[$__range])))', "1 · Started", instant=True),
    tgt(f'round(sum(increase({TR}{{event="AUTHORISED"}}[$__range])))', "2 · Authorised at the bank", "B", instant=True),
    tgt(f'round(sum(increase({TR}{{event="EXTENDED"}}[$__range])))', "3 · Extended (/extends)", "C", instant=True),
], 0, 8, 8, "Started → authorised → extended. The gap between bars is where the journey loses people.")
ts("State machine transitions", [tgt(f'sum by (event) (increase({TR}[$__rate_interval]))', "{{event}}")], 8, 16, stack=True,
   desc="REQUESTED, AUTHORISED, REJECTED_BY_USER, AUTHORISATION_EXPIRED, REVOKED_BY_USER, REVOKED_AT_TRANSMITTER, "
        "EXPIRED, EXTENDED, REJECTED_BY_TRANSMITTER.")
nl(8)
pie("Endings by reason (rejection.reason)",
    [tgt(f'round(sum by (reason) (increase({TR}{{to="REJECTED"}}[$__range])))', "{{reason}}", instant=True)], 0, 8, 8,
    "v3 has no REVOKED or EXPIRED status: everything ends in REJECTED, and the reason says what happened.")
pie("Who ended it (rejectedBy)",
    [tgt(f'round(sum by (rejected_by) (increase({TR}{{to="REJECTED"}}[$__range])))', "{{rejected_by}}", instant=True)], 8, 6, 8,
    "USER (rejected or revoked), ASPSP (the bank: expiry, technical issue) or TPP (this service).")
ts("Time to authorise (p50 / p95)", [
    tgt('histogram_quantile(0.5, sum by (le) (rate(ofci_consent_time_to_authorise_seconds_bucket[$__rate_interval])))', "p50"),
    tgt('histogram_quantile(0.95, sum by (le) (rate(ofci_consent_time_to_authorise_seconds_bucket[$__rate_interval])))', "p95", "B"),
], 14, 10, unit="s", desc="The authorisation window is 60 minutes; after that the consent becomes REJECTED/CONSENT_EXPIRED.")
nl(8)
bars("Consents by institution and status",
     [tgt('sum by (institution, status) (ofci_consents)', "{{institution}} · {{status}}", instant=True)], 0, 24, 6,
     "Requires OFCI_DB_GAUGES=true.")
nl(6)

# ---------------------------------------------------------------- tokens and distributed lock
row("Tokens · renewal with a distributed lock (pg_advisory_xact_lock)")
ts("Renewals by outcome", [
    tgt('sum by (outcome) (increase(ofci_token_refreshes_total[$__rate_interval]))', "{{outcome}}"),
], 0, 8, stack=True,
   desc="renewed = this replica used the refresh_token · reused = another replica (or request) had already renewed and "
        "the token was reused · rejected = the transmitter refused (consent ended) · error = technical failure. "
        "Without the lock, 'reused' would become 'rejected': the refresh_token rotates.")
ts("Lock wait (p50 / p95)", [
    tgt('histogram_quantile(0.5, sum by (le) (rate(ofci_token_refresh_lock_wait_seconds_bucket[$__rate_interval])))', "p50"),
    tgt('histogram_quantile(0.95, sum by (le) (rate(ofci_token_refresh_lock_wait_seconds_bucket[$__rate_interval])))', "p95", "B"),
], 8, 8, unit="s", desc="How long a request waited for another replica to finish renewing. The lock gives up after 10 s.")
ts("Postgres pools", [
    tgt('sum by (pool) (ofci_db_pool_connections{state="acquired"})', "{{pool}} in use"),
    tgt('sum by (pool) (ofci_db_pool_connections{state="max"})', "{{pool}} max", "B"),
    tgt('sum by (pool) (rate(ofci_db_pool_empty_acquires_total[$__rate_interval]))', "{{pool}} pool empty/s", "C"),
], 16, 8, desc="main = repositories · locks = dedicated pool for the renewal lock (separate so replicas waiting for the "
               "lock never take the connections of the one holding it). Read from pgxpool, without querying the database.")
nl(8)

# ---------------------------------------------------------------- security
row("Security · mTLS, RFC 8705 and FAPI-BR")
ts("Requests refused by the transmitter, by reason",
   [tgt('sum by (reason) (increase(mock_fapi_rejections_total[$__rate_interval]))', "{{reason}}")], 0, 16, stack=True,
   desc="token_cnf_mismatch = token used with another certificate (stolen token). pkce_mismatch = wrong code_verifier. "
        "invalid_client / invalid_request = invalid client assertion or request object.")
bars("Refusals by bank", [tgt('round(sum by (bank) (increase(mock_fapi_rejections_total[$__range])))', "{{bank}}", instant=True)],
     16, 8, 8)
nl(8)

# ---------------------------------------------------------------- transmitters
row("Institutions · calls from the service")
ts("p95 latency by API", [tgt('histogram_quantile(0.95, sum by (le, api) (rate(ofci_transmitter_calls_seconds_bucket{outcome="success"}[$__rate_interval])))',
                              "{{api}}", exemplar=True)], 0, 12, unit="s",
   desc="discovery, jwks, token:* (client_credentials, authorization_code, refresh_token), par, consents and the investments APIs. "
        "The points (exemplars) open the trace in Tempo.")
ts("Calls by outcome", [tgt('sum by (institution, outcome) (rate(ofci_transmitter_calls_seconds_count[$__rate_interval]))', "{{institution}} · {{outcome}}")],
   12, 12, unit="reqps", stack=True, desc="success, client_error (4xx), server_error (5xx) or network_error (includes TLS handshake failures).")
nl(8)
ts("Consent journey · p95 by route", [
    tgt(f'histogram_quantile(0.95, sum by (le, method, route) (rate({HTTP}_bucket{{route=~"/api/v1/consents.*"}}[$__rate_interval])))',
        "{{method}} {{route}}", exemplar=True),
], 0, 12, unit="s", desc="The points (exemplars) open the journey's trace in Tempo. POST /consents includes client_credentials + consent creation + PAR. "
                         "The callback includes the code exchange and validation of the id_token and of the token's binding to the certificate.")
ts("Lifecycle job", [
    tgt(f'sum(increase({HTTP}_count{{route="/internal/jobs/sync", status="200"}}[$__rate_interval]))', "runs (external cron)"),
    tgt('sum(increase(ofci_consent_sync_failures_total[$__rate_interval]))', "failures", "B"),
], 12, 12, desc="On a free tier the job runs from an external cron (GitHub Actions, every 3 h) so Postgres can scale to zero.")
nl(8)

# ---------------------------------------------------------------- API
row("Service API · RED")
ts("Requests by route", [tgt(f'sum by (method, route) (rate({HTTP}_count{{{API}}}[$__rate_interval]))',
                             "{{method}} {{route}}")], 0, 8, unit="reqps")
ts("4xx / 5xx errors", [tgt(f'sum by (route, status) (rate({HTTP}_count{{{API}, status=~"[45].."}}[$__rate_interval]))',
                            "{{status}} {{route}}")], 8, 8, unit="reqps",
   desc="403 CONSENT_NOT_ACTIVE and 404 are expected; 502/503 = transmitter in trouble; 500 = bug.")
ts("p95 / p99 latency", [
    tgt(f'histogram_quantile(0.95, sum by (le, route) (rate({HTTP}_bucket{{{API}}}[$__rate_interval])))', "p95 {{route}}", exemplar=True),
    tgt(f'histogram_quantile(0.99, sum by (le) (rate({HTTP}_bucket{{{API}}}[$__rate_interval])))', "p99 overall", "B"),
], 16, 8, unit="s", desc="The points (exemplars) open the request's trace in Tempo.")
nl(8)

# ---------------------------------------------------------------- runtime
row("Go runtime and platform")
ts("Memory", [tgt('process_resident_memory_bytes', "RSS {{instance}}"),
              tgt('go_memstats_heap_inuse_bytes', "heap in use {{instance}}", "B")], 0, 6, unit="bytes",
   desc="The free tier has 512 MB. The whole service (API + simulated bank) usually stays under 50 MB.")
ts("Goroutines", [tgt('go_goroutines', "{{instance}}")], 6, 6)
ts("GC (time per second)", [tgt('rate(go_gc_duration_seconds_sum[$__rate_interval])', "{{instance}}")], 12, 6, unit="s")
ts("Cold starts", [tgt('changes(process_start_time_seconds[$__rate_interval])', "{{instance}}")], 18, 6,
   desc="Each bar is a new process: the free instance scales to zero without traffic and wakes on the next request.")
nl(8)

row("Traces")
panel("table", "Journeys and consolidations (Tempo)",
      [{"datasource": T, "queryType": "traceql",
        "query": '{resource.service.name="ofci-api" && name=~"(GET|POST|DELETE) /api/.*"}',
        "limit": 20, "tableType": "traces", "refId": "A"}], 0, 24, 9, ds=T,
      desc="The service's HTTP spans with the 'ofb <api>' children of each call to the transmitter (OTLP/HTTP).")
nl(9)

def ds_var(name, label, kind):
    return {"name": name, "label": label, "type": "datasource", "query": kind, "current": {}, "hide": 0,
            "includeAll": False, "multi": False, "options": [], "refresh": 1, "regex": ""}


dash = {
    "uid": "ofci-investments-go", "title": "Open Finance Investments · Go",
    "tags": ["ofci", "open-finance", "fapi", "investments", "go"],
    "timezone": "browser", "schemaVersion": 39, "version": 2, "refresh": "30s",
    "time": {"from": "now-6h", "to": "now"}, "editable": True, "graphTooltip": 1,
    "description": "Go service: consolidated portfolio, data consent, token renewal with a distributed lock, "
                   "blocked attacks, calls to institutions, RED and runtime. Research prototype with simulated data.",
    "templating": {"list": [ds_var("ds_prom", "Prometheus", "prometheus"), ds_var("ds_tempo", "Tempo", "tempo")]},
    "annotations": {"list": [{"builtIn": 1, "datasource": {"type": "grafana", "uid": "-- Grafana --"}, "enable": True,
                              "hide": True, "iconColor": "rgba(0, 211, 255, 1)", "name": "Annotations & Alerts", "type": "dashboard"}]},
    "panels": panels,
}
out = pathlib.Path(__file__).parent / "ofci-investments-go.json"
out.write_text(json.dumps(dash, indent=2, ensure_ascii=False) + "\n")
print(f"{out}: {len(panels)} painéis")
