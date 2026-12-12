package mock

import (
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
)

const (
	statusAwaiting   = "AWAITING_AUTHORISATION"
	statusAuthorised = "AUTHORISED"
	statusRejected   = "REJECTED"
)

type mockConsent struct {
	ConsentID            string
	Bank, ClientID, CPF  string
	Permissions          []string
	Status               string
	CreationDateTime     time.Time
	StatusUpdateDateTime time.Time
	ExpirationDateTime   *time.Time
	RejectedBy, Reason   string
}

func (c *mockConsent) reject(now time.Time, by, reason string) {
	c.Status, c.StatusUpdateDateTime, c.RejectedBy, c.Reason = statusRejected, now, by, reason
}

// refresh aplica as regras de expiração da especificação, na leitura.
func (c *mockConsent) refresh(now time.Time) {
	switch {
	case c.Status == statusAwaiting && now.After(c.CreationDateTime.Add(60*time.Minute)):
		c.reject(now, "ASPSP", "CONSENT_EXPIRED")
	case c.Status == statusAuthorised && c.ExpirationDateTime != nil && !now.Before(*c.ExpirationDateTime):
		c.reject(now, "ASPSP", "CONSENT_MAX_DATE_REACHED")
	}
}

func (c mockConsent) dto() map[string]any {
	d := map[string]any{
		"consentId": c.ConsentID, "creationDateTime": c.CreationDateTime.Format(time.RFC3339), "status": c.Status,
		"statusUpdateDateTime": c.StatusUpdateDateTime.Format(time.RFC3339), "permissions": c.Permissions,
	}
	if c.ExpirationDateTime != nil {
		d["expirationDateTime"] = c.ExpirationDateTime.Format(time.RFC3339)
	}
	if c.Status == statusRejected {
		d["rejection"] = map[string]any{"rejectedBy": c.RejectedBy, "reason": map[string]string{"code": c.Reason}}
	}
	return d
}

// getConsent0 busca garantindo que pertence ao banco e ao cliente que pede.
func (s *Server) getConsent0(bank, clientID, id string) (mockConsent, *ofbError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.consents[id]
	if !ok || c.Bank != bank || c.ClientID != clientID {
		return mockConsent{}, fail(http.StatusNotFound, "NAO_ENCONTRADO", "Consentimento não encontrado")
	}
	c.refresh(s.now())
	return *c, nil
}

func (s *Server) updateConsent(id string, change func(*mockConsent) *ofbError) *ofbError {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.consents[id]
	if !ok {
		return fail(http.StatusNotFound, "NAO_ENCONTRADO", "Consentimento não encontrado")
	}
	c.refresh(s.now())
	cp := *c
	if e := change(&cp); e != nil {
		return e
	}
	*c = cp
	return nil
}

var supportedPermissions = []string{
	"ACCOUNTS_READ", "ACCOUNTS_BALANCES_READ", "ACCOUNTS_TRANSACTIONS_READ", "ACCOUNTS_OVERDRAFT_LIMITS_READ",
	"CREDIT_CARDS_ACCOUNTS_READ", "CREDIT_CARDS_ACCOUNTS_LIMITS_READ", "CREDIT_CARDS_ACCOUNTS_TRANSACTIONS_READ",
	"CREDIT_CARDS_ACCOUNTS_BILLS_READ", "CREDIT_CARDS_ACCOUNTS_BILLS_TRANSACTIONS_READ", "CUSTOMERS_PERSONAL_IDENTIFICATIONS_READ",
	"BANK_FIXED_INCOMES_READ", "CREDIT_FIXED_INCOMES_READ", "FUNDS_READ", "VARIABLE_INCOMES_READ", "TREASURE_TITLES_READ", "RESOURCES_READ",
}

func (s *Server) consentSelf(bank, id string) string {
	return s.mtls(bank) + "/open-banking/consents/v3/consents/" + id
}

func (s *Server) createConsent(w http.ResponseWriter, r *http.Request) {
	b, e := s.bank(r)
	if e == nil {
		var t issuedToken
		t, e = s.requireClientToken(b.ID, r, "consents")
		if e == nil {
			var body struct {
				Data struct {
					LoggedUser struct {
						Document struct{ Identification, Rel string }
					}
					Permissions        []string
					ExpirationDateTime *time.Time
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				e = fail(http.StatusBadRequest, "PARAMETRO_INVALIDO", "JSON inválido")
			}
			d := body.Data
			switch {
			case e != nil:
			case d.LoggedUser.Document.Rel != "CPF":
				e = fail(http.StatusUnprocessableEntity, "PARAMETRO_INVALIDO", "Apenas CPF é suportado")
			case !slices.Contains(d.Permissions, "RESOURCES_READ"):
				e = fail(http.StatusUnprocessableEntity, "PERMISSOES_PJ_INCORRETAS", "RESOURCES_READ é obrigatória")
			case slices.ContainsFunc(d.Permissions, func(p string) bool { return !slices.Contains(supportedPermissions, p) }):
				e = fail(http.StatusUnprocessableEntity, "PERMISSAO_INVALIDA", "Permissões não suportadas")
			case d.ExpirationDateTime != nil && !d.ExpirationDateTime.After(s.now()):
				e = fail(http.StatusUnprocessableEntity, "DATA_EXPIRACAO_INVALIDA", "expirationDateTime deve estar no futuro")
			}
			if e == nil {
				perms := slices.Compact(slices.Clone(d.Permissions))
				c := &mockConsent{ConsentID: b.urnPrefix() + ":" + uuid.NewString(), Bank: b.ID, ClientID: t.clientID,
					CPF: d.LoggedUser.Document.Identification, Permissions: perms, Status: statusAwaiting,
					CreationDateTime: s.now(), StatusUpdateDateTime: s.now(), ExpirationDateTime: d.ExpirationDateTime}
				s.mu.Lock()
				s.consents[c.ConsentID] = c
				s.mu.Unlock()
				writeJSON(w, http.StatusCreated, s.single(c.dto(), s.consentSelf(b.ID, c.ConsentID)))
				return
			}
		}
	}
	s.writeErr(w, e)
}

func (s *Server) getConsent(w http.ResponseWriter, r *http.Request) {
	b, e := s.bank(r)
	if e == nil {
		var t issuedToken
		if t, e = s.requireClientToken(b.ID, r, "consents"); e == nil {
			var c mockConsent
			if c, e = s.getConsent0(b.ID, t.clientID, r.PathValue("id")); e == nil {
				writeJSON(w, http.StatusOK, s.single(c.dto(), s.consentSelf(b.ID, c.ConsentID)))
				return
			}
		}
	}
	s.writeErr(w, e)
}

func (s *Server) deleteConsent(w http.ResponseWriter, r *http.Request) {
	b, e := s.bank(r)
	if e == nil {
		var t issuedToken
		if t, e = s.requireClientToken(b.ID, r, "consents"); e == nil {
			if _, e = s.getConsent0(b.ID, t.clientID, r.PathValue("id")); e == nil {
				e = s.updateConsent(r.PathValue("id"), func(c *mockConsent) *ofbError {
					switch c.Status {
					case statusRejected:
						return fail(http.StatusUnprocessableEntity, "CONSENTIMENTO_EM_STATUS_REJEITADO", "Consentimento já está rejeitado")
					case statusAuthorised:
						c.reject(s.now(), "USER", "CUSTOMER_MANUALLY_REVOKED")
					default:
						c.reject(s.now(), "USER", "CUSTOMER_MANUALLY_REJECTED")
					}
					return nil
				})
				if e == nil {
					s.revokeTokens(r.PathValue("id"))
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
		}
	}
	s.writeErr(w, e)
}

// extendConsent é a renovação (v3): exige o token do próprio consentimento e os headers do usuário presente.
func (s *Server) extendConsent(w http.ResponseWriter, r *http.Request) {
	b, e := s.bank(r)
	if e != nil {
		s.writeErr(w, e)
		return
	}
	c, e := s.requireConsent(b.ID, r, "", "")
	if e != nil {
		s.writeErr(w, e)
		return
	}
	var body struct {
		Data struct {
			ExpirationDateTime time.Time
			LoggedUser         struct {
				Document struct{ Identification string }
			}
		}
	}
	err := json.NewDecoder(r.Body).Decode(&body)
	switch {
	case c.ConsentID != r.PathValue("id"):
		e = fail(http.StatusForbidden, "FORBIDDEN", "Token de outro consentimento")
	case r.Header.Get("x-fapi-customer-ip-address") == "" || r.Header.Get("x-customer-user-agent") == "":
		e = fail(http.StatusBadRequest, "PARAMETRO_NAO_INFORMADO", "x-fapi-customer-ip-address e x-customer-user-agent são obrigatórios")
	case err != nil:
		e = fail(http.StatusBadRequest, "PARAMETRO_INVALIDO", "JSON inválido")
	case body.Data.LoggedUser.Document.Identification != c.CPF:
		e = fail(http.StatusUnprocessableEntity, "DEPENDE_MULTIPLA_ALCADA", "O usuário logado não é o titular do consentimento")
	case c.ExpirationDateTime != nil && !body.Data.ExpirationDateTime.After(*c.ExpirationDateTime):
		e = fail(http.StatusUnprocessableEntity, "DATA_EXPIRACAO_INVALIDA", "A nova data deve ser posterior à atual")
	}
	if e != nil {
		s.writeErr(w, e)
		return
	}
	newExp := body.Data.ExpirationDateTime.UTC()
	_ = s.updateConsent(c.ConsentID, func(mc *mockConsent) *ofbError { mc.ExpirationDateTime = &newExp; return nil })
	updated, _ := s.getConsent0(b.ID, c.ClientID, c.ConsentID)
	writeJSON(w, http.StatusCreated, s.single(updated.dto(), s.consentSelf(b.ID, c.ConsentID)+"/extends"))
}

// revokeInBankApp simula o usuário revogando direto no app do banco, fora do OFCI.
func (s *Server) revokeInBankApp(w http.ResponseWriter, r *http.Request) {
	b, e := s.bank(r)
	id := r.URL.Query().Get("consentId")
	if e == nil {
		e = s.updateConsent(id, func(c *mockConsent) *ofbError {
			if c.Bank != b.ID || c.Status != statusAuthorised {
				return fail(http.StatusUnprocessableEntity, "CONSENTIMENTO_NAO_AUTORIZADO", "Só consentimentos autorizados podem ser revogados")
			}
			c.reject(s.now(), "USER", "CUSTOMER_MANUALLY_REVOKED")
			return nil
		})
	}
	if e != nil {
		s.writeErr(w, e)
		return
	}
	s.revokeTokens(id)
	writeJSON(w, http.StatusOK, map[string]string{"consentId": id, "status": statusRejected, "reason": "CUSTOMER_MANUALLY_REVOKED"})
}

func (s *Server) toggleFault(w http.ResponseWriter, r *http.Request) {
	b, e := s.bank(r)
	if e != nil {
		s.writeErr(w, e)
		return
	}
	on := r.URL.Query().Get("enabled") == "true"
	s.SetUnavailable(b.ID, on)
	writeJSON(w, http.StatusOK, map[string]any{"bank": b.ID, "investmentsUnavailable": on})
}
