#!/usr/bin/env bash
# Carteira consolidada e máquina de estados do consentimento, de ponta a ponta.
# Uso: ./scripts/demo.sh [CPF]   (com o serviço no ar: make run  ou  docker compose up --build)
# Requer curl e jq. Banco simulado embutido em $API/mock. Não é recomendação de investimento.
set -euo pipefail

API=${API:-http://localhost:8080}
BANK_FRONT=${BANK_FRONT:-$API/mock}
INVESTOR=${1:-39053344705}
I=(-H "X-User-Cpf: $INVESTOR")

step() { printf '\n\033[1;32m==> %s\033[0m\n' "$*"; }
share_view() { jq -r --arg k "$1" '.[$k][] | "   \((.share * 1000 | round) / 10)%\t\(.label)\tR$ \(.amount)"'; }
history() { curl -fsS "$API/api/v1/consents/$1/history" "${I[@]}" | jq -r '.[] | "   \(.sequence). \(.event)  \(.from // "-") → \(.to)  \(.rejection.reason // "")"'; }

# Cria o consentimento no OFCI e "clica" na tela do banco. Imprime o id do consentimento.
connect() {
  local bank=$1 decision=${2:-approve} groups=${3:-INVESTIMENTOS} created url callback
  created=$(curl -fsS -X POST "$API/api/v1/consents" "${I[@]}" -H 'Content-Type: application/json' \
    -d "{\"institutionId\":\"$bank\",\"dataGroups\":[\"$groups\"]}")
  url=$(jq -r .authorizationUrl <<<"$created")
  callback=$(curl -fsS -o /dev/null -w '%{redirect_url}' -X POST "${url%%\?*}/decision" \
    -H 'Content-Type: application/x-www-form-urlencoded' --data "${url#*\?}&decision=$decision")
  curl -fsS -o /dev/null "$callback"
  jq -r .consent.id <<<"$created"
}

step "Instituições descobertas no Diretório"
curl -fsS "$API/api/v1/institutions" | jq -r '.[] | "   \(.id)  \(.name)  CNPJ \(.cnpj)"'

step "1. O investidor autoriza o compartilhamento de investimentos no Banco A e no Banco B (PAR + PKCE + mTLS)"
bankA=$(connect banco-a)
connect banco-b >/dev/null
history "$bankA"

step "2. Carteira consolidada: 5 APIs × 2 bancos, lidas em paralelo via mTLS"
portfolio=$(curl -fsS "$API/api/v1/investments/portfolio?profile=MODERADO" "${I[@]}")
jq -r '"   \(.positions | length) posições · investido R$ \(.totals.invested) · hoje R$ \(.totals.gross) bruto / R$ \(.totals.net) líquido · rentabilidade bruta \((.totals.grossReturn * 1000 | round) / 10)%"' <<<"$portfolio"
echo "   por classe:"; share_view byProduct <<<"$portfolio"
echo "   por instituição:"; share_view byInstitution <<<"$portfolio"

step "3. O que só a consolidação mostra"
jq -r '.alerts[] | "   [\(.severity)] \(.message)"' <<<"$portfolio"

step "4. Simulação de rebalanceamento para o perfil moderado (não é recomendação de investimento)"
jq -r '.rebalancing.moves[] | "   \(.label): \((.currentShare * 1000 | round) / 10)% → \((.targetShare * 1000 | round) / 10)%  (\(if .amount > 0 then "aportar" else "reduzir" end) R$ \(.amount | if . < 0 then -. else . end))"' <<<"$portfolio"
jq -r '.rebalancing.fgcAdjustments[] | "   antes de tudo: tirar R$ \(.amount) de \(.issuer) para voltar ao limite do FGC"' <<<"$portfolio"

step "5. Banco B fora do ar: a carteira sai parcial e diz o que ficou de fora"
curl -fsS -X POST "$BANK_FRONT/admin/banco-b/faults/investments-unavailable?enabled=true" >/dev/null
curl -fsS "$API/api/v1/investments/portfolio" "${I[@]}" | jq -r '"   complete: \(.complete) · " + ([.sources[] | "\(.institutionId) \(.status)"] | join(" · ")), "   alertas de FGC: \([.alerts[] | select(.kind == "FGC_LIMIT_EXCEEDED")] | length) (o risco some quando falta um banco)"'
curl -fsS -X POST "$BANK_FRONT/admin/banco-b/faults/investments-unavailable?enabled=false" >/dev/null

step "6. Renovação: POST /consents/{id}/extends"
current=$(curl -fsS "$API/api/v1/consents/$bankA" "${I[@]}" | jq -r .expiresAt)
new=$(date -u -d "${current} + 60 days" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -j -f %Y-%m-%dT%H:%M:%SZ -v+60d "$current" +%Y-%m-%dT%H:%M:%SZ)
curl -fsS -X POST "$API/api/v1/consents/$bankA/extends" "${I[@]}" -H 'Content-Type: application/json' \
  -d "{\"expirationDateTime\":\"$new\"}" | jq -r '"   expira em \(.expiresAt) · renovações: \(.extensions)"'

step "7. Usuário recusa na tela do Banco B"
history "$(connect banco-b reject)"

step "8. Usuário revoga direto no app do Banco B (fora do OFCI): a próxima consolidação descobre"
bankB=$(connect banco-b)
external=$(curl -fsS "$API/api/v1/consents/$bankB" "${I[@]}" | jq -r .transmitterConsentId)
curl -fsS -X POST "$BANK_FRONT/admin/banco-b/consents/revoke?consentId=$external" >/dev/null
curl -fsS "$API/api/v1/investments/portfolio" "${I[@]}" | jq -r '"   " + ([.sources[] | "\(.institutionId) \(.status)"] | join(" · "))'
history "$bankB"

step "9. Usuário revoga pelo OFCI"
curl -fsS -X DELETE "$API/api/v1/consents/$bankA" "${I[@]}" | jq -r '"   \(.status) · \(.rejection.reason)"'

step "10. Métricas"
curl -fsS "$API/metrics" | grep -E '^ofci_(investments_consolidations_total|consent_transitions_total)' | head -8 | sed 's/^/   /'
