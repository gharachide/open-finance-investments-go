// Package shared reúne os tipos do domínio usados por todos os contextos: CPF, identificadores e erros de negócio.
package shared

import (
	"errors"
	"fmt"
)

// Kind classifica um erro de negócio. Cada Kind vira um status HTTP e um `code` estável no envelope de erro
// (o equivalente às subclasses de DomainException do projeto Kotlin).
type Kind string

const (
	KindNotFound             Kind = "NOT_FOUND"
	KindInvalidConsentState  Kind = "INVALID_CONSENT_STATE"
	KindConsentNotActive     Kind = "CONSENT_NOT_ACTIVE"
	KindInvalidAuthorization Kind = "INVALID_AUTHORIZATION"
	KindInvalidRequest       Kind = "INVALID_REQUEST"
)

// DomainError é um erro de negócio esperado (não é bug): o adaptador HTTP traduz para Problem Details.
type DomainError struct {
	Kind    Kind
	Message string
}

func (e *DomainError) Error() string { return e.Message }

func newErr(k Kind, format string, args ...any) error {
	return &DomainError{Kind: k, Message: fmt.Sprintf(format, args...)}
}

func NotFound(format string, args ...any) error { return newErr(KindNotFound, format, args...) }
func InvalidState(format string, args ...any) error {
	return newErr(KindInvalidConsentState, format, args...)
}
func NotActive(format string, args ...any) error {
	return newErr(KindConsentNotActive, format, args...)
}
func InvalidAuthorization(format string, args ...any) error {
	return newErr(KindInvalidAuthorization, format, args...)
}
func InvalidRequest(format string, args ...any) error {
	return newErr(KindInvalidRequest, format, args...)
}

// KindOf devolve o Kind de um erro de domínio (em qualquer ponto da cadeia de wrap) ou "".
func KindOf(err error) Kind {
	var de *DomainError
	if errors.As(err, &de) {
		return de.Kind
	}
	return ""
}
