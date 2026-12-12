package ofb

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/gharachide/open-finance-investments-go/internal/app"
	"github.com/gharachide/open-finance-investments-go/internal/domain/shared"
)

// Directory lê /participants do Diretório (como no Diretório Central do Open Finance Brasil) e transforma cada
// Authorisation Server com a API de consentimentos numa instituição. Nada de URL fixa: issuer e base das APIs
// vêm do Diretório. Se ele estiver fora, mantém a última lista conhecida.
type Directory struct {
	URL    string
	HTTP   *http.Client
	Log    *slog.Logger
	OnLoad func(n int)
	list   atomic.Pointer[[]app.Institution]
}

var _ app.InstitutionDirectory = (*Directory)(nil)

func (d *Directory) All() []app.Institution {
	if p := d.list.Load(); p != nil {
		return *p
	}
	return nil
}

func (d *Directory) Find(id shared.InstitutionID) (app.Institution, bool) {
	for _, i := range d.All() {
		if i.ID == id {
			return i, true
		}
	}
	return app.Institution{}, false
}

// Set substitui a lista (testes e configuração estática).
func (d *Directory) Set(list []app.Institution) { d.list.Store(&list) }

type participant struct {
	RegistrationNumber   string `json:"RegistrationNumber"`
	AuthorisationServers []struct {
		CustomerFriendlyName    string `json:"CustomerFriendlyName"`
		OpenIDDiscoveryDocument string `json:"OpenIDDiscoveryDocument"`
		APIResources            []struct {
			APIFamilyType         string `json:"ApiFamilyType"`
			APIDiscoveryEndpoints []struct {
				APIEndpoint string `json:"ApiEndpoint"`
			} `json:"ApiDiscoveryEndpoints"`
		} `json:"ApiResources"`
	} `json:"AuthorisationServers"`
}

// Refresh recarrega o Diretório. Erros mantêm a lista anterior.
func (d *Directory) Refresh(ctx context.Context) error {
	if d.URL == "" {
		return nil
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(d.URL, "/")+"/participants", nil)
	resp, err := d.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("diretório respondeu HTTP %d", resp.StatusCode)
	}
	var ps []participant
	if err := json.NewDecoder(resp.Body).Decode(&ps); err != nil {
		return err
	}
	var list []app.Institution
	for _, p := range ps {
		for _, as := range p.AuthorisationServers {
			var consents string
			for _, r := range as.APIResources {
				if r.APIFamilyType == "consents" && len(r.APIDiscoveryEndpoints) > 0 {
					consents = r.APIDiscoveryEndpoints[0].APIEndpoint
				}
			}
			if consents == "" {
				continue
			}
			base, _, _ := strings.Cut(consents, "/consents/")
			list = append(list, app.Institution{
				ID: shared.InstitutionID(Slug(as.CustomerFriendlyName)), Name: as.CustomerFriendlyName, CNPJ: p.RegistrationNumber,
				Issuer: strings.TrimSuffix(as.OpenIDDiscoveryDocument, "/.well-known/openid-configuration"), APIBaseURL: base,
			})
		}
	}
	if len(list) == 0 {
		return fmt.Errorf("diretório sem instituições")
	}
	d.Set(list)
	if d.OnLoad != nil {
		d.OnLoad(len(list))
	}
	ids := make([]string, len(list))
	for i, inst := range list {
		ids[i] = string(inst.ID)
	}
	d.Log.InfoContext(ctx, "diretório carregado", "institutions", len(list), "ids", ids)
	return nil
}

// Run recarrega a cada intervalo. A primeira carga tenta algumas vezes (o Diretório pode estar subindo junto).
func (d *Directory) Run(ctx context.Context, every time.Duration) {
	for attempt := 0; attempt < 10; attempt++ {
		if err := d.Refresh(ctx); err == nil {
			break
		} else {
			d.Log.WarnContext(ctx, "diretório indisponível na inicialização", "attempt", attempt+1, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(attempt+1) * 500 * time.Millisecond):
		}
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := d.Refresh(ctx); err != nil {
				d.Log.WarnContext(ctx, "diretório indisponível, mantendo a lista conhecida", "known", len(d.All()), "error", err)
			}
		}
	}
}

var nonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

// Slug: "Banco A" -> "banco-a" (sem acentos).
func Slug(name string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(strings.ToLower(name)) {
		if r < 0x300 || r > 0x36f { // remove marcas combinantes
			b.WriteRune(r)
		}
	}
	return strings.Trim(nonAlnum.ReplaceAllString(b.String(), "-"), "-")
}
