# Open Finance Investments · Go

*[English](README.md) · Português*

Projeto de pesquisa para fintechs e implementação de referência, **open source**, de uma carteira de investimentos consolidada sobre o Open Finance
Brasil: o usuário autoriza o compartilhamento de investimentos em mais de uma instituição, o serviço lê as cinco
APIs de investimentos de cada uma (via mTLS, com tokens vinculados ao certificado) e mostra a carteira inteira,
com os riscos que nenhum banco sozinho enxerga.

> **Protótipo.** Bancos, carteiras e dados de mercado são **simulados** (Banco A, Banco B, Banco C S.A.,
> Empresa D, Securitizadora E, Gestora A e B são fictícios; CDI, Selic e IPCA são premissas fixas). Não é um produto
> em produção nem está ligado a instituições reais. Para receber dados de verdade, a empresa precisa ser
> participante autorizada pelo Banco Central e cadastrada no Diretório do Open Finance, ou operar com uma.
> **Não é recomendação de investimento.**

Este repositório é a migração para Go da parte de investimentos (e da base de consentimento de dados) do projeto
Kotlin/Spring *Open Finance Consent & Investments*. O porquê, os tradeoffs e os números estão em
[docs/MIGRACAO.md](docs/MIGRACAO.md).

## Em 30 segundos

```bash
make run              # ou: go run ./cmd/ofci   (sem Docker, sem banco: tudo em memória)
./scripts/demo.sh     # em outro terminal (requer curl e jq)
```

Com Postgres: `docker compose up --build`. API em `http://localhost:8080`, contrato em `/openapi.yaml`.

## O que a demo mostra

O investidor comprou CDB do **mesmo emissor** (Banco C S.A.) pelo Banco A e pelo Banco B. Nenhum dos dois passa do
limite de R$ 250 mil do FGC. Somados, passam. Só a consolidação mostra isso:

```
==> 3. O que só a consolidação mostra
   [HIGH] R$ 302.614,09 em Banco C S.A. somando banco-a e banco-b: R$ 52.614,09 acima do limite de R$ 250.000,00 do FGC ...
   [MEDIUM] Banco C S.A. concentra 45,9% da carteira (limite sugerido: 20,0%)
   [INFO] LCI Banco A 92% CDI vence em 2026-12-20
   [INFO] BANCC4 (Banco C PN) está 13,3% abaixo do custo de compra
==> 5. Banco B fora do ar: a carteira sai parcial e diz o que ficou de fora
   complete: false · banco-a OK · banco-b UNAVAILABLE
   alertas de FGC: 0 (o risco some quando falta um banco)
```

(os valores mudam com a data: os rendimentos são calculados até hoje.)

## O que está implementado

- **Consentimento de dados (Consents API v3)** como máquina de estados com trilha de auditoria imutável:
  `AWAITING_AUTHORISATION → AUTHORISED → REJECTED`, com recusa, expiração da janela de 60 min, revogação pelo
  usuário, revogação no app do banco (detectada no 401 ou pelo job de ciclo de vida) e renovação (`/extends`).
- **Segurança FAPI-BR**: mTLS no back-channel, `private_key_jwt` (PS256), PAR com request object assinado,
  PKCE S256, `iss` no retorno (RFC 9207, contra mix-up), `state` de uso único, validação do `id_token` e do vínculo
  do access token ao nosso certificado (RFC 8705, `cnf.x5t#S256`), `x-fapi-interaction-id` ponta a ponta.
- **Tokens cifrados** com AES-256-GCM no mesmo formato do `TokenCipher.kt` (`Base64(IV‖ct‖tag)`), lidos e
  gravados pelos dois serviços. Em produção a chave é obrigatória; um token ilegível vira "autorize de novo", não 500.
- **As 5 APIs de investimentos** (`bank-fixed-incomes`, `credit-fixed-incomes`, `treasure-titles`, `funds`,
  `variable-incomes`): lista paginada, detalhe e saldo, em paralelo com no máximo 6 chamadas simultâneas por
  instituição; uma goroutine por instituição.
- **Análise**: alocação por classe, instituição, emissor, indexador e liquidez; rentabilidade bruta, líquida e
  anualizada; alertas de FGC (somando instituições, só produtos cobertos), concentração por emissor privado,
  vencimento em 30 dias e posição no prejuízo; rebalanceamento simulado por perfil.
- **Banco simulado** com dois bancos e um Diretório de participantes, as mesmas regras de segurança e falhas
  injetáveis (`/mock/admin/...`), embutido no mesmo binário.
- **Várias réplicas**: a renovação de tokens (refresh_token rotativo) é serializada entre réplicas com
  `pg_advisory_xact_lock`, num pool de conexões próprio.
- **Observabilidade**: métricas Prometheus com os mesmos nomes `ofci_*` do projeto Kotlin, traces
  OpenTelemetry (OTLP/HTTP), logs JSON com `fapi_interaction_id` e `trace_id` e CPF sempre mascarado.
  Exemplars com `trace_id` nos histogramas de latência (do ponto no gráfico ao trace no Tempo). Dashboard do
  Grafana e regras de alerta em [deploy/grafana](deploy/grafana), runbook em [docs/runbook.md](docs/runbook.md);
  ambiente local completo com `docker compose --profile observability up`.

Fora do escopo desta migração: API de contas e Pix Automático (continuam no projeto Kotlin; a base de
consentimento e mTLS é a mesma).

## Arquitetura

Hexagonal, sem framework: `net/http` da biblioteca padrão e montagem explícita em `internal/bootstrap`.

```
cmd/ofci                 binário único: serve | mock | migrate | pki | version
internal/domain          regras puras (consent, investment, auth, shared) — sem I/O
internal/app             casos de uso e portas (interfaces)
internal/adapter
  ├─ httpapi             REST + Problem Details + /metrics + /openapi.yaml
  ├─ ofb                 cliente FAPI-BR (mTLS, JWT, PAR, tokens) e Diretório
  ├─ postgres            pgx + goose (migrações embutidas)
  └─ memory              repositórios em memória (dev e testes)
internal/mock            transmissora simulada (Banco A, Banco B, Diretório)
internal/security        TokenCipher, chaves e JWT PS256
internal/pki             PKI de desenvolvimento (CNPJ no otherName 2.16.76.1.3.3)
internal/observability   métricas, logs e tracing
migrations               SQL compatível com o esquema do projeto Kotlin
```

## Configuração

Tudo por variável de ambiente (padrões de desenvolvimento seguros para rodar localmente).
`OFCI_ENV=production` exige chave de cifra, chave de assinatura, `DATABASE_URL` e `OFCI_JOBS_TOKEN`.

| Variável | Padrão | Para quê |
|---|---|---|
| `PORT` / `OFCI_HTTP_ADDR` | `8080` | porta HTTP |
| `OFCI_PUBLIC_URL` | `http://localhost:$PORT` | URL que o navegador enxerga (redirect e tela do banco simulado) |
| `DATABASE_URL` | vazio (memória) | Postgres |
| `OFCI_TOKEN_ENCRYPTION_KEY` | aleatória | AES-256 em Base64 |
| `OFCI_SIGNING_KEY_PATH` / `_PEM` | efêmera | chave RSA do `private_key_jwt` |
| `OFCI_MOCK` | `embedded` | `off` para usar outro Diretório (`OFCI_DIRECTORY_URL`) |
| `OFCI_SYNC_INTERVAL` | `60s` | job de ciclo de vida interno; `0` desliga (use o cron externo) |
| `OFCI_JOBS_TOKEN` | vazio | protege `POST /internal/jobs/sync` |
| `OFCI_METRICS_USER` / `_PASSWORD` | vazio | basic auth em `/metrics` |
| `OFCI_DB_GAUGES` | `false` | gauge `ofci_consents` lido do banco a cada scrape |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | vazio | liga a exportação de traces |
| `LOG_FORMAT` / `LOG_LEVEL` | `json` / `INFO` | logs |

Deploy gratuito (Koyeb + Neon + Grafana Cloud + GitHub Actions): [deploy/README.md](deploy/README.md).

## Testes

```bash
make test                                   # unitários + ponta a ponta (memória), com -race
OFCI_TEST_DATABASE_URL=postgres://... make test   # os mesmos ponta a ponta sobre Postgres
```

Os testes ponta a ponta sobem o binário inteiro em processo, com mTLS de verdade num listener local, e
reproduzem os cenários do projeto Kotlin: carteira com dois bancos e FGC somado, banco fora do ar, revogação no
app do banco, consentimento só de contas, token roubado com certificado de outra empresa (401), handshake sem
certificado, mix-up, `state` reutilizado, isolamento entre usuários, renovação, revogação e métricas. O teste de
integração do Postgres cria o esquema com as migrações Flyway do projeto Kotlin, grava dados no formato dele
(inclusive um token cifrado pelo `TokenCipher.kt`) e confirma que o serviço Go lê e continua gravando.

Além disso, todo pedido feito pelos testes ponta a ponta passa por um validador de contrato (kin-openapi) que
confere pedido e resposta contra o `openapi.yaml` servido, e a suíte falha se alguma rota não estiver documentada
ou alguma operação documentada não for exercitada. No fim, o dashboard e os alertas do Grafana são conferidos
contra o `/metrics` real: métrica, rótulo ou valor inexistente quebra o teste.

## Licença

MIT.
