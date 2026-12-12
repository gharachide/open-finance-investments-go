# Erros da API (RFC 9457 · Problem Details)

Toda resposta de erro tem `Content-Type: application/problem+json` e os campos `type`, `title`, `status`,
`detail` e `code`. O `type` aponta para a seção correspondente deste arquivo. O header `x-fapi-interaction-id`
de resposta (devolvido em todas as chamadas) ajuda a achar a requisição nos logs.

## not-found
**404**. O consentimento não existe **ou é de outro usuário** (a API não revela qual dos dois).

## invalid-consent-state
**409**. A operação não vale no estado atual, por exemplo renovar um consentimento `REJECTED` ou revogar duas vezes.

## consent-not-active
**403**. O consentimento não está `AUTHORISED` (expirou, foi revogado no app do banco ou recusado).

## invalid-authorization
**400**. O retorno da tela do banco não passou nas verificações: `state` desconhecido ou já usado, `iss` de
outro emissor (ataque de mix-up, RFC 9207), `id_token` inválido ou access token sem vínculo com o nosso
certificado (RFC 8705).

## invalid-request
**422**. Pedido válido como JSON mas inválido para o domínio (grupo de dados desconhecido, data de expiração no
passado ou além do limite).

## bad-request
**400**. Header `X-User-Cpf` ausente ou com CPF inválido, JSON malformado, UUID inválido.

## transmitter-error
**502/503**. A instituição transmissora respondeu com erro (502) ou não respondeu (503, rede/TLS/5xx). Campos
extras: `institutionId` e, quando houver, `transmitterErrorCode`. Na carteira consolidada isso **não** vira
erro: a instituição aparece em `sources` com `UNAVAILABLE` e `complete` fica `false`.

## unauthorized
**401**. `POST /internal/jobs/sync` sem o `Authorization: Bearer <OFCI_JOBS_TOKEN>` correto.

## internal-error
**500**. Erro inesperado; o detalhe fica só no log.
