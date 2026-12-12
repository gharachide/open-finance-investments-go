# Deploy gratuito (hobby)

Arquitetura de referência, custo US$ 0 no uso de demonstração. Os limites dos planos gratuitos mudam: confira as
páginas oficiais antes de publicar.

```
 navegador ──HTTPS──▶  Koyeb (free, 512 MB / 0,1 vCPU)          Neon Postgres (free, escala a zero)
                       └─ ofci serve (binário Go, ~10-30 MB RSS) ─── pgx (TLS) ──▶ consents, transições, tokens
                          ├─ API /api/v1/...                                     (tokens cifrados AES-256-GCM)
                          ├─ banco simulado: front-channel em /mock
                          └─ banco simulado: back-channel mTLS em 127.0.0.1:8443
 GitHub Actions ── cron a cada 3 h ── POST /internal/jobs/sync (Bearer OFCI_JOBS_TOKEN)
 GitHub Actions ── CI (testes + Postgres de serviço) ── imagem em ghcr.io
 Grafana Cloud (free) ── scrape de /metrics (basic auth) + traces OTLP/HTTP
```

## 1. Banco: Neon

1. Crie um projeto (região mais próxima da instância do app) e copie a connection string **pooled**
   (`...-pooler...neon.tech/...?sslmode=require`).
2. Nada mais: `ofci serve` aplica as migrações (goose, embutidas no binário) na inicialização. Para rodar à parte:
   `DATABASE_URL=... ofci migrate`.

O pool usa o modo de execução simples do pgx (`QueryExecModeExec`), compatível com o PgBouncer do Neon em modo
transação, e fecha conexões ociosas em 2 min para o banco poder escalar a zero.

**Mais de uma réplica:** a renovação de tokens usa `pg_advisory_xact_lock` num pool próprio de 2 conexões. A forma
`_xact_` funciona atrás do PgBouncer em modo transação (a forma de sessão não). Sem `DATABASE_URL`, o lock é só do
processo: rode uma réplica.

**Por que não há ticker interno em produção hobby:** o job de 60 s do projeto Kotlin acordaria o banco o tempo
todo (~730 h/mês de computação, acima do que o plano gratuito oferece). Aqui `OFCI_SYNC_INTERVAL=0` e o GitHub
Actions chama `POST /internal/jobs/sync` a cada 3 h. O mesmo vale para `OFCI_DB_GAUGES` (gauge lido do banco a
cada scrape): deixe desligado com Neon.

## 2. App: Koyeb

Serviço Web a partir da imagem `ghcr.io/<usuario>/<repo>:latest` (publicada pelo CI), porta 8080, health check
HTTP em `/healthz`. Variáveis (as marcadas com 🔒 como *secret*):

| Variável | Valor |
|---|---|
| `OFCI_ENV` | `production` (falha na inicialização se faltar segredo) |
| `OFCI_PUBLIC_URL` | `https://<app>.koyeb.app` |
| `DATABASE_URL` 🔒 | connection string pooled do Neon |
| `OFCI_TOKEN_ENCRYPTION_KEY` 🔒 | `openssl rand -base64 32` (a mesma do serviço Kotlin, se for migrar dados) |
| `OFCI_SIGNING_KEY_PEM` 🔒 | `openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048` |
| `OFCI_JOBS_TOKEN` 🔒 | `openssl rand -hex 32` |
| `OFCI_SYNC_INTERVAL` | `0` |
| `OFCI_METRICS_USER` / `OFCI_METRICS_PASSWORD` 🔒 | credenciais do scrape |
| `OTEL_EXPORTER_OTLP_ENDPOINT` / `OTEL_EXPORTER_OTLP_HEADERS` 🔒 | endpoint OTLP do Grafana Cloud (opcional) |

A instância gratuita dorme depois de um período sem tráfego e acorda na próxima requisição. O binário Go fica
pronto em ~0,5 s (≈3 s com 0,1 vCPU, quase tudo geração da PKI de desenvolvimento), então o "cold start" é
dominado pela própria plataforma. **O banco simulado guarda estado em memória**: quando a instância dorme,
os consentimentos gravados no Postgres passam a apontar para tokens que o banco simulado esqueceu, e a próxima
leitura os marca como encerrados. Para uma demo isso é aceitável e honesto; para manter estado, rode o mock
separado (`ofci mock`) num host sempre ligado.

### Alternativa: Google Cloud Run

Mesmo container, `--port 8080 --min-instances 0 --max-instances 1 --memory 256Mi --cpu 1`. A cota sempre
gratuita cobre uma demo com folga, mas exige conta de faturamento (cartão). Use o Cloud Scheduler (3 jobs
gratuitos) ou o mesmo workflow do GitHub para o job de ciclo de vida.

### Por que não Fly.io ou Render

Fly.io exige plano pago com cartão para máquinas novas. O Render gratuito dorme após 15 min com ~1 min para
acordar, e o Postgres gratuito expira em 30 dias.

## 3. Observabilidade: Grafana Cloud

- **Métricas:** integração "Metrics Endpoint" apontando para `https://<app>/metrics` com basic auth. O scrape não
  toca o Postgres (os gauges de pool vêm da memória do pgxpool), então não impede o banco de escalar a zero.
- **Dashboard:** importe [grafana/ofci-investments-go.json](grafana/ofci-investments-go.json) (Dashboards → New →
  Import) e escolha os datasources Prometheus e Tempo do stack nas variáveis do topo. É gerado por
  [grafana/generate_dashboard.py](grafana/generate_dashboard.py).
- **Alertas:** [grafana/alerts.yml](grafana/alerts.yml) (17 regras, formato Prometheus/Mimir), com runbook em
  [docs/runbook.md](../docs/runbook.md). `promtool check rules` valida o arquivo.
- **Exemplars (do gráfico ao trace):** o `/metrics` entrega exemplars com `trace_id` em OpenMetrics. Para
  levá-los ao Grafana Cloud, use um agente com `send_exemplars`:
  [observability/alloy.alloy](observability/alloy.alloy) (Grafana Alloy). O scrape sem agente não documenta
  suporte a exemplars. No datasource Prometheus, ligue `trace_id` ao Tempo em *Exemplars*. Localmente:
  `OTEL_EXPORTER_OTLP_ENDPOINT=http://tempo:4318 docker compose --profile observability up --build` sobe
  Prometheus, Tempo e Grafana já configurados (http://localhost:3000).
- **Traces:** defina `OTEL_EXPORTER_OTLP_ENDPOINT` e `OTEL_EXPORTER_OTLP_HEADERS` com os valores da página
  "OpenTelemetry" do stack. Sem essas variáveis nada é exportado.
- **Logs:** JSON em stdout com `fapi_interaction_id`, `trace_id` e `span_id`; CPF sempre mascarado.

## 4. mTLS em PaaS: a limitação que define o desenho

Koyeb, Cloud Run e similares terminam o TLS no proxy deles: **o certificado de cliente nunca chega ao app**. Por
isso o banco simulado roda no mesmo binário, com o back-channel mTLS num listener local (`127.0.0.1:8443`,
`RequireAndVerifyClientCert`), e só o front-channel (tela de autorização) passa pelo proxy. O mTLS de **saída**
(OFCI → transmissora), que é o que uma receptora real precisa, funciona em qualquer PaaS.
