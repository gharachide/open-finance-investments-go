package mock

import "net/http"

// participants imita o endpoint público /participants do Diretório Central (subconjunto dos campos).
func (s *Server) participants(w http.ResponseWriter, _ *http.Request) {
	var out []map[string]any
	for _, b := range s.cfg.Banks {
		base := s.mtls(b.ID) + "/open-banking"
		api := func(family, version, path string) map[string]any {
			return map[string]any{"ApiFamilyType": family, "ApiVersion": version,
				"ApiDiscoveryEndpoints": []map[string]string{{"ApiEndpoint": base + path}}}
		}
		out = append(out, map[string]any{
			"OrganisationId": nameUUID("org:" + b.ID), "Status": "Active", "OrganisationName": b.Name + " S.A.",
			"RegistrationNumber": b.CNPJ,
			"AuthorisationServers": []map[string]any{{
				"AuthorisationServerId":   nameUUID("as:" + b.ID),
				"CustomerFriendlyName":    b.Name,
				"OpenIDDiscoveryDocument": s.issuer(b.ID) + "/.well-known/openid-configuration",
				"ApiResources": []map[string]any{
					api("consents", "3.2.0", "/consents/v3/consents"),
					api("bank-fixed-incomes", "1.0.4", "/bank-fixed-incomes/v1/investments"),
					api("credit-fixed-incomes", "1.0.4", "/credit-fixed-incomes/v1/investments"),
					api("treasure-titles", "1.0.3", "/treasure-titles/v1/investments"),
					api("funds", "1.0.3", "/funds/v1/investments"),
					api("variable-incomes", "1.2.2", "/variable-incomes/v1/investments"),
				},
			}},
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) discovery(w http.ResponseWriter, r *http.Request) {
	b, e := s.bank(r)
	if e != nil {
		s.writeErr(w, e)
		return
	}
	iss := s.issuer(b.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                iss,
		"authorization_endpoint":                s.cfg.FrontChannelBaseURL + "/" + b.ID + "/auth/authorize",
		"pushed_authorization_request_endpoint": s.mtls(b.ID) + "/auth/par",
		"token_endpoint":                        s.mtls(b.ID) + "/auth/token",
		"jwks_uri":                              iss + "/auth/jwks",
		// RFC 8705: endpoints que exigem mTLS e tokens vinculados ao certificado
		"mtls_endpoint_aliases": map[string]string{
			"token_endpoint": s.mtls(b.ID) + "/auth/token", "pushed_authorization_request_endpoint": s.mtls(b.ID) + "/auth/par",
		},
		"tls_client_certificate_bound_access_tokens":       true,
		"require_pushed_authorization_requests":            true,
		"token_endpoint_auth_methods_supported":            []string{"private_key_jwt"},
		"token_endpoint_auth_signing_alg_values_supported": []string{"PS256"},
		"request_object_signing_alg_values_supported":      []string{"PS256"},
		"id_token_signing_alg_values_supported":            []string{"PS256"},
		"code_challenge_methods_supported":                 []string{"S256"},
		"grant_types_supported":                            []string{"authorization_code", "client_credentials", "refresh_token"},
		"response_types_supported":                         []string{"code"},
		"scopes_supported": []string{"openid", "consents", "accounts", "resources", "bank-fixed-incomes",
			"credit-fixed-incomes", "funds", "variable-incomes", "treasure-titles"},
	})
}

func (s *Server) jwks(w http.ResponseWriter, r *http.Request) {
	b, e := s.bank(r)
	if e != nil {
		s.writeErr(w, e)
		return
	}
	writeJSON(w, http.StatusOK, s.keys[b.ID].PublicJWKS())
}
