# Runbook dos alertas

Alertas definidos em [deploy/grafana/alerts.yml](../deploy/grafana/alerts.yml). Os painéis citados estão no
dashboard `OFCI Go · carteira consolidada e consentimento` ([deploy/grafana](../deploy/grafana)). Protótipo com
bancos simulados: os passos descrevem o que fazer numa operação real.

## ConsentConversionLow
Menos da metade dos consentimentos iniciados foi autorizada. Veja "Funil no período" e "Encerramentos por motivo":
muitos `CUSTOMER_MANUALLY_REJECTED` indicam pedido de permissões que assusta; muitos `CONSENT_EXPIRED`, tela do
banco com problema. Confira "Jornada de consentimento · p95 por rota" e erros 5xx em `POST /api/v1/consents`.

## ConsentAuthorisationExpiring
Usuários abandonam a tela do banco (janela de 60 min). Mesmo diagnóstico do anterior, focado na instituição.

## RevocationsAtTransmitterSpike
Muitas revogações feitas no app do banco. Não é falha técnica: avise produto. Confirme que as transições
`REVOKED_AT_TRANSMITTER` têm `rejected_by=USER`.

## ConsentSyncFailing
O job de ciclo de vida não conseguiu consultar `GET /consents/{id}` em alguma instituição. Veja "Chamadas por
resultado": `network_error` costuma ser certificado (validade, cadeia) ou DNS; `client_error` 401 em
`token:client_credentials` indica chave de assinatura ou JWKS fora de sincronia com o Diretório.

## LifecycleCronNotRunning
O workflow `lifecycle-sync` não está chamando o serviço. Verifique no GitHub se o workflow está habilitado
(crons de repositórios sem atividade por 60 dias são desligados), os secrets `OFCI_URL` e `OFCI_JOBS_TOKEN` e o
log da última execução. Dá para rodar na hora com "Run workflow".

## TokenRefreshRejected
A transmissora respondeu `invalid_grant` ao refresh. Esperado quando o usuário revogou no banco (o consentimento
vira `REJECTED`). Se aparecer sem revogações e logo depois de um deploy com várias réplicas, o lock distribuído não
está ativo: com `DATABASE_URL` vazia cada réplica usa o próprio mutex e duas podem gastar o mesmo refresh_token
rotativo. Rode as réplicas sempre com Postgres.

## TokenRefreshLockContention
Requisições esperam muito pelo lock de renovação: a transmissora está lenta no endpoint de token (veja "Latência
p95 por API", `token:refresh_token`) ou o pool `locks` (2 conexões por réplica) está pequeno para o volume.
O lock desiste em 10 s e a requisição falha com erro técnico, sem encerrar o consentimento.

## DatabasePoolExhausted
Pedidos de conexão encontram o pool vazio. `main`: aumente `OFCI_DB_MAX_CONNS` (limite do plano do Postgres) ou
procure consultas lentas. `locks`: veja TokenRefreshLockContention.

## InvestmentConsolidationDegraded
Mais de 10% das carteiras saíram incompletas. Veja "Situação por instituição": `UNAVAILABLE` é API fora do ar
(confirme em "Chamadas por resultado"); `CONSENT_ENDED` é revogação. Carteira incompleta esconde o alerta de FGC,
por isso a resposta da API traz `complete: false`.

## CertificateBoundTokenMisuse
Um token vinculado ao certificado do OFCI foi apresentado por outra conexão mTLS: indício de vazamento. Numa
operação real: revogue os consentimentos afetados, rotacione a chave de cifra do cofre se houver suspeita de
acesso ao banco e acione segurança. No banco simulado, é o cenário de teste "token roubado".

## FapiRejectionsHigh
Muitas recusas de segurança no banco simulado. `invalid_client` em massa: JWKS do OFCI mudou (chave de
assinatura nova sem atualizar o Diretório).

## TransmitterHighErrorRate / TransmitterHighLatencyP95
Uma instituição está falhando ou lenta. Nada a fazer do nosso lado além de confirmar que é só ela; a carteira
continua saindo parcial.

## DirectoryEmpty
O Diretório não respondeu na inicialização e não há lista conhecida. Confira `OFCI_DIRECTORY_URL` (ou o mock
embutido) e os logs `diretório indisponível`.

## OfciApiDown
O scrape falha há 5 min. Em plano gratuito, confira o painel da plataforma (instância parada, deploy falhando,
limite de memória). O `/healthz` não depende do banco; o `/readyz` sim.

## OfciApi5xx
Mais de 5% de 5xx. 502/503 vêm da transmissora (`TRANSMITTER_ERROR`); 500 é bug: procure `erro inesperado` nos
logs pelo `x-fapi-interaction-id`.

## MemoryNearFreeTierLimit
RSS acima de 400 MB, perto dos 512 MB do plano gratuito. Não é esperado (o serviço costuma ficar abaixo de
50 MB): investigue vazamento de goroutines ("Goroutines") e respostas grandes das transmissoras.
