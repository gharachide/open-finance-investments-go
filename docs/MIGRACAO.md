# Migração da carteira de investimentos para Go

Documento de decisão e plano. Escopo: a parte de **investimentos** do projeto Kotlin/Spring
*Open Finance Consent & Investments* e a base que ela usa (consentimento de dados, segurança FAPI-BR, cofre de
tokens, banco simulado). API de contas e Pix Automático ficam fora desta etapa.

> Protótipo com bancos e dados simulados. Não é recomendação de investimento.

## 1. Resumo

| | Kotlin/Spring na JVM (antes) | Kotlin/Spring nativo (GraalVM) | Go (depois) |
|---|---|---|---|
| Processos para a demo | 2 JVMs (API + banco simulado) | 2 binários nativos | 1 binário estático (API + banco simulado embutido) |
| Memória (RSS) depois de 200 consolidações | API 540 MB + mock 447 MB (sem limite); 372 + 302 MB com `MaxRAM=512m` | API 335 MB + mock 225 MB (sem limite); 229 + 177 MB com `-Xmx128m` | **~30 MB** no total |
| Inicialização até "pronto" | 7,6 s (todos os núcleos); 6,0 s com 1 núcleo | ~1 s; 2,8 s com 1 vCPU; 12,7 s com 0,1 vCPU | **0,5 s** (container, com Postgres e migrações); ~3 s com 0,1 vCPU |
| 200 consolidações (10 em paralelo, 2 bancos × 5 APIs) | 7,4 s a frio; 3,8 s aquecido | 3,8 a 5,9 s (sem JIT: aquecer não ajuda) | **0,6 s** |
| Artefato | 2 fat jars (63 MB + 47 MB) + JRE | 2 binários (159 MB + 114 MB), sem JRE | binário de 21 MB; imagem distroless ~35 MB |
| Build | Gradle (jar) | **~9 min e 6,5 GB de RAM** (native-image) | segundos |
| Cabe no plano gratuito (512 MB, 0,1 vCPU)? | Não (os dois serviços somam ~670 MB) | Memória sim, CPU não: 200 consolidações em 140 a 191 s, com 4 erros 500 | Sim, com folga (17 s na mesma caixa) |
| Custo mensal da demo | VM/plano pago | plano com mais CPU | **US$ 0** (Koyeb + Neon + Grafana Cloud + GitHub) |
| Resultado da carteira | — | idêntico ao da JVM | **idêntico** ao do Kotlin, valor por valor (ver §6) |

Medições feitas em 05/12/2026 na mesma máquina, mesmo Postgres 16, mesma PKI e o mesmo roteiro (2
consentimentos + 200 chamadas a `GET /api/v1/investments/portfolio`). São números de uma demo, não um benchmark
de produção: a JVM sem `-Xmx` usa a memória que encontra. A coluna do meio responde à pergunta óbvia ("e se o
Kotlin virasse imagem nativa?") com a mesma medição; os detalhes estão no §2.1. O ponto não é "Java é lento", é que
**o plano gratuito tem 512 MB e 0,1 vCPU**, e nessa caixa só o Go cabe sem ajuste nenhum.

## 2. Por que migrar

1. **Custo zero de verdade.** Os planos gratuitos que sobraram em 2026 são pequenos: Koyeb (512 MB, 0,1 vCPU,
   sem cartão), Cloud Run (cota sempre gratuita, com cartão). Fly.io passou a exigir plano pago e o Render
   gratuito dorme em 15 min com ~1 min para acordar. Uma JVM com Spring Boot não sobe com folga em 0,1 vCPU, e dois
   serviços não cabem em 512 MB.
2. **Escala a zero é o modelo dos planos gratuitos.** App e banco dormem quando ninguém usa. Inicialização em
   meio segundo transforma o "cold start" em detalhe; 6 a 60 s de JVM transformam em erro de timeout.
3. **Menos peças para um protótipo open source.** Um binário, um `go run`, nenhuma JDK, nenhum Gradle. Quem
   clona o repositório roda a demo em segundos e sem Docker.
4. **Domínio pequeno e estável.** A máquina de estados do consentimento e a análise da carteira são código
   puro e bem testado: dá para portar com paridade verificável, sem reescrever regras.

### 2.1 E o Kotlin como imagem nativa (GraalVM)?

Antes de reescrever, vale medir a alternativa que mantém o código: Spring Boot 3 com AOT compilado pelo GraalVM.
Foi feito no mesmo repositório Kotlin (Spring Boot 3.5, Kotlin 2.2, plugin `org.graalvm.buildtools.native`
0.10.6), com a mesma máquina (4 núcleos), o mesmo Postgres e o mesmo roteiro das outras colunas.

**Build.** O GraalVM CE 21 não compila a API: o `native-image` aborta com *"Frame states being merged are
incompatible"* ao analisar o código de corrotina do Pix Automático (`PaymentContext.refresh`). Com o GraalVM CE
25.0.1 compila. A API leva 4m16 a 4m32 de `native-image` (pico de 6,5 GB de RAM, 8 mil tipos registrados para
reflection, binário de 159 MB); o banco simulado, 3m08 a 3m47 (4,8 GB, 114 MB). Somando o Gradle, ~9 min por
build dos dois, contra segundos no Go. Cabe num runner do GitHub Actions, mas não na máquina de build de um plano
gratuito, e cada mudança no código passa a esperar esse tempo para ser validada como nativa.

**Reflection: compilou sem erro, quebrou ao rodar.** Nenhum problema apareceu no build. Foi preciso rodar a
demo inteira (`scripts/demo.sh`) para achar quatro, cada um com um rebuild:

1. O banco simulado lê `mock-transmitter.yml` (nome próprio, para conviver com a API nos testes). O AOT só embute
   `application*.yml`: o binário subiu na porta 8080, sem TLS. Corrigido com `RuntimeHints` para o arquivo.
2. Os DTOs que a API lê **como cliente** (Diretório e respostas das transmissoras) não são vistos pelo AOT, que
   só registra os tipos de controller. O Diretório voltava vazio ("Type definition error") e nenhum banco
   aparecia. Corrigido com um `RuntimeHintsRegistrar` que varre os pacotes `ofb` e `config` no build.
3. O `kotlin-reflect` precisa dos metadados de `kotlin.collections.EmptyList`/`EmptyMap` para serializar
   `emptyList()`. Uma API de investimentos do Banco A sem posições respondia 500 e a carteira saía com 7 de 12
   posições, marcada como incompleta.
4. O banco simulado lê payloads JWS com o `ObjectMapper` direto e responde erros como `ResponseEntity<*>`: o Pix
   falhava no primeiro passo e a revogação no app do banco virava 500. Corrigido registrando o módulo todo.

Depois disso a demo roda do começo ao fim (Pix, investimentos, consentimento, mTLS) sem nenhum `ERROR` no log, e
a carteira é idêntica à da JVM, valor por valor. Sobram avisos inofensivos (Flyway não consegue varrer
`resource:`, mas as migrações rodam; `Unsafe` do OpenTelemetry) e uma perda real: `JvmGcMetrics` não tem
notificações de GC na imagem nativa, então os painéis de GC do dashboard Kotlin ficam vazios. A suíte de testes
continua rodando na JVM; nada garante que um DTO novo não quebre só no nativo, a não ser rodar `nativeTest` ou a
demo contra o binário no CI, o que acrescenta mais ~9 min.

**Medições** (RSS por `/proc`; "200x" = 200 consolidações, 10 em paralelo):

| Cenário | Pronto em | RSS ocioso (API + mock) | 200x a frio / aquecido | RSS depois (API + mock) |
|---|---|---|---|---|
| Sem limite, 4 núcleos (3 rodadas) | 0,9 a 1,1 s | 205 + 166 MB | 3,8 a 5,9 s / 3,9 a 4,6 s | 335 a 363 + 223 a 232 MB |
| `-Xmx256m` | 1,3 s | 206 + 165 MB | 5,4 s / 4,4 s | 260 + 213 MB |
| `-Xmx128m` | 0,8 s | 181 + 141 MB | 5,6 s / 5,1 s | 229 + 177 MB |
| `-Xmx64m` | 0,9 s | 168 + 121 MB | 6,7 s / 7,1 s | 182 + 153 MB |
| Container 512 MB, 1 vCPU (os dois juntos) | 2,8 s | 203 + 167 MB | 11,4 s / 9,4 s | 282 + 231 MB (cgroup: 325 MiB) |
| Container 512 MB, **0,1 vCPU** | 12,7 s | 205 + 152 MB | **191 s (4 × HTTP 500) / 140 s** | 271 + 205 MB (cgroup: 289 MiB) |
| Go, container 512 MB, 1 vCPU | 1,7 s | — | 1,4 s / 1,4 s | 28 MB (cgroup: 13 MiB) |
| Go, container 512 MB, 0,1 vCPU | 3,3 s | — | 17 s / 18 s | 32 MB (cgroup: 15 MiB) |

O piso de ~170 MB de RSS por processo vem do próprio binário (heap da imagem e código pré-inicializados), não do
heap de trabalho: com `-Xmx64m` o processo ocioso ainda ocupa 168 MB. No cgroup o número é menor porque as
páginas do binário, mapeadas de arquivo, são contadas como cache. Os 4 erros a 0,1 vCPU foram
`HikariPool ... Connection is not available, request timed out after 30000ms`: com 10 requisições em paralelo
e CPU para pouco mais de uma, as conexões não voltam ao pool a tempo.

**Leitura.** A imagem nativa resolve o que mais pesava na JVM: sobe em ~1 s em vez de 6 a 7,6 s e usa cerca de
metade da memória, o que põe os dois serviços dentro de 512 MB. Não resolve a CPU: sem JIT e com o GC serial, a
vazão fica no nível da JVM fria, e a 0,1 vCPU a demo fica 8 a 11 vezes mais lenta que o Go na mesma caixa e
derruba requisições. O preço é um build de ~9 min com 6,5 GB, um compilador mais novo que o JDK do projeto e uma
classe de erro (reflection) que só aparece em runtime. Para quem quer manter o Kotlin num plano pago com mais CPU,
é uma opção razoável; para o objetivo deste documento (US$ 0, 0,1 vCPU) não muda a decisão.

As mudanças no Kotlin (plugin, hints) e os scripts de medição estão em `kotlin-native/` no pacote da entrega.

## 3. Arquitetura escolhida

```
 navegador ──HTTPS──▶  Koyeb free (ou Cloud Run)                  Neon Postgres free
                       ofci serve (binário Go)                     (escala a zero em 5 min)
                       ├─ /api/v1/...  REST, Problem Details       ▲
                       ├─ /mock/...    tela do banco simulado      │ pgx, modo compatível com PgBouncer
                       ├─ 127.0.0.1:8443  back-channel mTLS ───────┘
                       ├─ /metrics  ◀── scrape do Grafana Cloud (basic auth)
                       └─ OTLP/HTTP ──▶ Grafana Cloud Tempo
 GitHub Actions: CI (testes com Postgres de serviço, govulncheck) → imagem no GHCR
 GitHub Actions: cron a cada 3 h → POST /internal/jobs/sync (Bearer)
```

**Código:** arquitetura hexagonal igual à do Kotlin (`domain` → `app` → `adapter`), sem framework. A montagem que o
Spring fazia por anotação virou uma função explícita (`internal/bootstrap`), usada tanto pelo `main` quanto
pelos testes ponta a ponta.

**Bibliotecas** (todas open source, poucas e maduras): `pgx` (Postgres), `goose` (migrações embutidas no
binário), `go-jose` (JWT PS256), `shopspring/decimal` (dinheiro, com `RoundBank` = `HALF_EVEN` do
`BigDecimal`), `prometheus/client_golang`, OpenTelemetry, `x/sync/errgroup`. Roteamento, TLS, mTLS, JSON, logs
estruturados (`slog`) e HTML vêm da biblioteca padrão.

| Kotlin/Spring | Go |
|---|---|
| Spring MVC + Tomcat | `net/http` com padrões de rota com método (`GET /api/v1/consents/{id}`) |
| Spring Boot autoconfig | `internal/bootstrap` (montagem explícita) |
| Flyway | goose, SQL `create … if not exists` (adota o banco do Kotlin) |
| JdbcClient | pgx (sem ORM) |
| Micrometer + Actuator | client_golang, mesmos nomes de métrica `ofci_*`; `/healthz`, `/readyz` |
| Micrometer Tracing | OpenTelemetry SDK, OTLP/HTTP |
| Logback + MDC | `slog` com handler que injeta `fapi_interaction_id`, `trace_id`, `span_id` |
| springdoc / Swagger UI | `openapi.yaml` escrito à mão e servido em `/openapi.yaml` |
| corrotinas / virtual threads | goroutines + `errgroup` com limite |
| `@Scheduled` | ticker opcional **ou** endpoint para cron externo |
| JCA `AES/GCM/NoPadding` | `crypto/cipher` GCM, mesmo formato de bytes |

## 4. Tradeoffs: o que se perde

- **Ecossistema Spring.** Segurança, validação, Actuator, springdoc e autoconfiguração vinham prontos. Em Go,
  cada um é código explícito (poucas centenas de linhas, mas é código para manter). O `openapi.yaml` agora é
  escrito à mão; o teste de contrato (kin-openapi) impede que ele divirja dos handlers, mas a documentação deixa
  de ser gerada do código.
- **Exemplars no Grafana Cloud pedem um agente.** O serviço emite exemplars (trace_id) como o Kotlin, mas o
  scrape sem agente do Grafana Cloud não documenta suporte a eles; o caminho documentado é Grafana Alloy (ou
  Prometheus) com `send_exemplars`, um processo a mais rodando em algum lugar. Localmente, o perfil
  `observability` do docker-compose já liga tudo.
- **Expressividade do Kotlin.** `sealed class`, `data class` com `copy`, `when` exaustivo e null-safety somem.
  A máquina de estados em Go usa tipos-valor e erros explícitos; é mais verbosa e o compilador não avisa quando
  falta um caso no `switch`. Um cuidado específico de Go apareceu na portagem: `append` num slice compartilhado
  pode alterar o histórico de outra cópia do agregado; o código clona antes de anexar.
- **Duas linguagens durante a transição.** Até o corte, contas e Pix Automático seguem em Kotlin. Quem
  mantém precisa conhecer as duas, e o esquema do banco precisa continuar compatível com os dois.
- **Lock de renovação de token exige Postgres.** O refresh_token é rotativo: se duas réplicas renovarem o mesmo
  consentimento ao mesmo tempo, a segunda recebe `invalid_grant` e o consentimento seria encerrado. O Kotlin usava
  um mutex do processo (só uma réplica). O Go usa `pg_advisory_xact_lock` num pool dedicado, o que custa uma
  conexão segurada durante cada renovação (raras: uma por consentimento a cada ~15 min de uso). Sem Postgres, o
  lock volta a ser do processo.
- **Banco simulado com estado em memória e embutido.** Em PaaS o TLS termina no proxy da plataforma, então
  mTLS de *entrada* não chega ao app. Por isso o mock roda no mesmo processo, com o back-channel mTLS em
  `127.0.0.1`. É fiel ao protocolo, mas: (a) se a instância dorme, o mock esquece tokens e consentimentos, e os
  registros no Postgres passam a ser encerrados na próxima leitura; (b) a demo pública não mostra o mTLS da
  internet, só o local. O modo separado (`ofci mock`, docker-compose `split`) continua disponível.
- **Limites dos planos gratuitos.** Neon: 100 horas de computação por projeto/mês e 0,5 GB. Koyeb: instância
  dorme sem tráfego. GitHub Actions: o cron pode atrasar. Grafana Cloud: 14 dias de retenção. Serve para
  demo e portfólio, não para produção com usuários.
- **Job de ciclo de vida menos frequente.** No Kotlin rodava a cada 60 s; com banco serverless isso mantém o
  Postgres acordado ~730 h/mês. Agora roda a cada 3 h via cron externo. A detecção de revogação feita no app do
  banco continua imediata na próxima leitura (401 → `GET /consents`); só a expiração passiva e a limpeza de
  sessões ficam mais lentas. O ticker interno continua disponível (`OFCI_SYNC_INTERVAL`) para quem roda em VM.
- **Gauge de consentimentos por situação** ficou opcional (`OFCI_DB_GAUGES`), pelo mesmo motivo: um scrape por
  minuto acordaria o banco.

## 5. Ganhos

**Operação e custo**
- 1 binário estático de 21 MB, imagem distroless sem shell, rodando como não-root.
- ~30 MB de RSS contra ~1 GB dos dois serviços JVM; pronto em 0,5 s contra 6 a 8 s.
- US$ 0/mês na arquitetura acima, sem cartão no caminho Koyeb.
- `go run ./cmd/ofci` roda a demo inteira sem Docker, sem banco e sem JDK.

**Correções de comportamento** (descobertas na portagem, cada uma coberta por teste)
- **Sincronização depois de um 401** na leitura de investimentos: no Kotlin, uma falha nessa consulta escapava
  do `catch` e derrubava a consolidação inteira; agora a instituição sai como `UNAVAILABLE` e o resto da carteira
  continua.
- **Token ilegível** (chave trocada ou dado adulterado) vira "autorize de novo" (`nil` + aviso no log) em vez
  de erro 500.
- **Refresh recusado** (`invalid_grant`) é tratado como consentimento encerrado na transmissora, não como falha
  técnica genérica.
- **Ordem determinística** das fontes da carteira (por instituição); no Kotlin dependia de qual banco respondia
  primeiro.
- **Histórico em 2 consultas** em vez de 1+N ao listar consentimentos.
- **Listas de produtos em paralelo** (no Kotlin, as 5 listas eram sequenciais; só detalhe e saldo eram paralelos).
- **CPF mascarado por construção** nos logs (`slog.LogValuer`), inclusive em `%#v`.
- **Mensagens de erro da transmissora** resumidas (`HTTP 503 em treasure-titles:list: SERVICO_INDISPONIVEL (...)`)
  em vez do corpo bruto.
- **Repositório de cofre sem logger** não derruba mais o processo (achado pelo teste de integração).

**Operação com mais de uma réplica** (antes limitada a uma)
- Lock distribuído na renovação de tokens (`pg_advisory_xact_lock`), com espera limitada a 10 s e pool próprio
  para que réplicas esperando nunca tomem as conexões de quem detém o lock. Um teste ponta a ponta põe 6 "réplicas"
  renovando o mesmo consentimento ao mesmo tempo: com o lock, 1 renova e 5 reaproveitam; sem ele, a transmissora
  responde `invalid_grant` e o consentimento cai.
- Métricas novas: `ofci_token_refreshes_total{outcome}`, `ofci_token_refresh_lock_wait_seconds`,
  `ofci_db_pool_*`.

**Contrato e observabilidade verificados por teste**
- Teste de contrato com kin-openapi: todo pedido dos testes ponta a ponta é validado (pedido e resposta) contra o
  `openapi.yaml` servido pelo próprio serviço; toda rota registrada precisa estar documentada e toda operação
  documentada precisa ser exercitada. Na primeira execução ele achou três divergências reais no contrato (severidade
  `INFO` ausente do enum, 400 não documentado nas rotas com `X-User-Cpf`, `/openapi.yaml` não documentado).
- Dashboard do Grafana (44 painéis) e 17 regras de alerta adaptados aos rótulos do client_golang. Um teste confere
  que toda métrica, rótulo e valor usados neles existem no `/metrics` real depois da suíte; as consultas também
  foram executadas num Prometheus de verdade e o dashboard importado num Grafana.

**Do painel ao trace (exemplars)**
- Os histogramas `http_server_requests_seconds` e `ofci_transmitter_calls_seconds` levam `trace_id` e `span_id`
  como exemplar (OpenMetrics em `/metrics`). Só há exemplar quando o span é gravado e amostrado, ou seja, quando o
  trace vai de fato para o Tempo: sem exportador configurado, nenhum ponto leva a um trace inexistente.
- Um teste manda uma consolidação com `traceparent` conhecido e confere que os dois histogramas ficaram com esse
  `trace_id` e que os `span_id` são o do span HTTP e o de uma chamada `ofb <api>` do mesmo trace. Verificado
  também com Prometheus, Tempo e Grafana reais: o exemplar consultado no Prometheus abre um trace de 25 spans
  no Tempo (requisição, sincronização do consentimento e as chamadas mTLS às 5 APIs).

**Segurança preservada** (testes ponta a ponta): mTLS obrigatório, `private_key_jwt`, PAR assinado, PKCE S256,
RFC 9207 contra mix-up, `state` de uso único, RFC 8705 (token roubado com certificado de outra empresa recebe
401), CNPJ do certificado no `otherName` 2.16.76.1.3.3, tokens cifrados com AES-256-GCM e chave obrigatória em
produção (a correção do `TokenCipher.kt` está mantida e o formato é o mesmo).

## 6. Como a paridade foi verificada

1. **Testes portados.** Os cenários dos testes do Kotlin (domínio, casos de uso e ponta a ponta) foram
   reescritos em Go: as funções de teste, todas com `-race`, rodando em memória e sobre Postgres 16.
2. **Mesma carteira, valor por valor.** Kotlin e Go rodaram lado a lado com a mesma PKI e o mesmo roteiro. O
   JSON de `GET /api/v1/investments/portfolio?profile=MODERADO` foi comparado campo a campo: totais (investido
   R$ 597.069,98; bruto R$ 691.184,03; líquido R$ 675.888,41; IR R$ 15.295,62), as 12 posições, alocações,
   alertas e rebalanceamento são **idênticos**. As únicas diferenças são de ordem: as fontes (o Go ordena por
   instituição) e a lista de posições dentro de um alerta.
3. **Mesmo banco de dados.** Um teste de integração cria o esquema com as migrações Flyway do Kotlin (V1 e V2),
   grava dados no formato dele, inclusive um token cifrado pelo `TokenCipher.kt`, aplica as migrações do Go por
   cima e confirma que o Go lê, decifra e continua gravando sem violar nenhuma constraint.
4. **Mesma PKI.** Os serviços Kotlin (API e banco simulado) subiram e completaram o fluxo FAPI com os certificados gerados pelo Go (CNPJ no `otherName`).
5. **Mesmos IDs de investimento.** O banco simulado gera os IDs com o mesmo algoritmo do
   `UUID.nameUUIDFromBytes` do Java.

## 7. Plano de corte (strangler fig)

Sem big bang. O banco é compartilhado e o esquema é compatível nos dois sentidos durante a transição.

| Fase | O que acontece | Como voltar atrás |
|---|---|---|
| 0. Preparação | Publicar a imagem Go. Copiar `OFCI_TOKEN_ENCRYPTION_KEY` e a chave de assinatura (ou registrar o novo JWKS no Diretório). | — |
| 1. Sombra | Go numa cópia do banco (as leituras também gravam transições, como expiração), recebendo tráfego espelhado de `GET /investments/portfolio`; comparar respostas como no §6. | desligar o Go |
| 2. Leitura | Proxy manda `GET /api/v1/investments/portfolio` e `GET /api/v1/consents*` para o Go. | rota de volta no proxy |
| 3. Escrita | Criação, callback, renovação e revogação de consentimento de dados vão para o Go, com um `redirect_uri` próprio registrado no Diretório (`OFCI_REDIRECT_URI`), já que o callback do Kotlin também atende o Pix Automático. | rota de volta; o Kotlin lê tudo o que o Go gravou |
| 4. Jobs | Desligar o `@Scheduled` de consentimentos de dados no Kotlin e ligar o cron do Go. | religar |
| 5. Limpeza | Kotlin fica só com contas e Pix Automático (ou é portado na próxima etapa). | — |

Pontos de atenção: as duas aplicações não podem rodar o job de sincronização ao mesmo tempo sobre os mesmos
consentimentos (fase 4 resolve); a tabela `authorization_sessions` é compartilhada com o Pix Automático
(coluna `purpose`): o Go só consome sessões de `DATA_SHARING` e nunca apaga uma jornada de Pix em andamento
(coberto pelo teste de integração).

## 8. Próximos passos sugeridos

- Portar contas e Pix Automático, se o objetivo for desligar a JVM por completo.
- Enviar as métricas por OTLP (push) direto do serviço para o Grafana Cloud, o que traria exemplars sem agente e
  sem scrape externo; exige conferir como os nomes `ofci_*` são traduzidos na ingestão OTLP.

Feitos depois da primeira entrega: lock distribuído na renovação de tokens, teste de contrato com kin-openapi,
dashboard/alertas do Grafana com os rótulos do client_golang e exemplars (ver §5).
