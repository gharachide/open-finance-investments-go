package shared

import (
	"regexp"

	"github.com/google/uuid"
)

var institutionPattern = regexp.MustCompile(`^[a-z0-9-]{2,64}$`)

// InstitutionID identifica uma transmissora no Diretório (ex.: banco-a).
type InstitutionID string

func ParseInstitutionID(raw string) (InstitutionID, error) {
	if !institutionPattern.MatchString(raw) {
		return "", InvalidRequest("InstitutionId inválido: %s", raw)
	}
	return InstitutionID(raw), nil
}

func (i InstitutionID) String() string { return string(i) }

// ConsentID é o id interno do consentimento no OFCI (não confundir com o consentId da transmissora).
type ConsentID uuid.UUID

func NewConsentID() ConsentID { return ConsentID(uuid.New()) }

func ParseConsentID(raw string) (ConsentID, error) {
	u, err := uuid.Parse(raw)
	if err != nil {
		return ConsentID{}, InvalidRequest("id de consentimento inválido: %s", raw)
	}
	return ConsentID(u), nil
}

func (c ConsentID) String() string  { return uuid.UUID(c).String() }
func (c ConsentID) UUID() uuid.UUID { return uuid.UUID(c) }
