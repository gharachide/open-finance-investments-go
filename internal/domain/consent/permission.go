// Package consent é o agregado de consentimento de dados (Consents API v3 do Open Finance Brasil),
// do ponto de vista da instituição receptora.
package consent

import (
	"errors"
	"slices"
)

// Permission segue exatamente o enum `permissions` da especificação.
type Permission string

const (
	AccountsRead                         Permission = "ACCOUNTS_READ"
	AccountsBalancesRead                 Permission = "ACCOUNTS_BALANCES_READ"
	AccountsTransactionsRead             Permission = "ACCOUNTS_TRANSACTIONS_READ"
	AccountsOverdraftLimitsRead          Permission = "ACCOUNTS_OVERDRAFT_LIMITS_READ"
	CreditCardsAccountsRead              Permission = "CREDIT_CARDS_ACCOUNTS_READ"
	CreditCardsAccountsLimitsRead        Permission = "CREDIT_CARDS_ACCOUNTS_LIMITS_READ"
	CreditCardsAccountsTransactionsRead  Permission = "CREDIT_CARDS_ACCOUNTS_TRANSACTIONS_READ"
	CreditCardsAccountsBillsRead         Permission = "CREDIT_CARDS_ACCOUNTS_BILLS_READ"
	CreditCardsAccountsBillsTransactions Permission = "CREDIT_CARDS_ACCOUNTS_BILLS_TRANSACTIONS_READ"
	CustomersPersonalIdentificationsRead Permission = "CUSTOMERS_PERSONAL_IDENTIFICATIONS_READ"
	BankFixedIncomesRead                 Permission = "BANK_FIXED_INCOMES_READ"
	CreditFixedIncomesRead               Permission = "CREDIT_FIXED_INCOMES_READ"
	FundsRead                            Permission = "FUNDS_READ"
	VariableIncomesRead                  Permission = "VARIABLE_INCOMES_READ"
	TreasureTitlesRead                   Permission = "TREASURE_TITLES_READ"
	ResourcesRead                        Permission = "RESOURCES_READ"
)

// AllPermissions na ordem da especificação.
var AllPermissions = []Permission{
	AccountsRead, AccountsBalancesRead, AccountsTransactionsRead, AccountsOverdraftLimitsRead,
	CreditCardsAccountsRead, CreditCardsAccountsLimitsRead, CreditCardsAccountsTransactionsRead,
	CreditCardsAccountsBillsRead, CreditCardsAccountsBillsTransactions, CustomersPersonalIdentificationsRead,
	BankFixedIncomesRead, CreditFixedIncomesRead, FundsRead, VariableIncomesRead, TreasureTitlesRead, ResourcesRead,
}

// ParsePermission devolve false para valores fora da especificação.
func ParsePermission(s string) (Permission, bool) {
	p := Permission(s)
	return p, slices.Contains(AllPermissions, p)
}

// DataGroup é o agrupamento que o usuário escolhe na tela. A especificação proíbe pedir permissões
// "soltas": cada agrupamento vai inteiro e sempre acompanhado de RESOURCES_READ.
type DataGroup string

const (
	GroupCadastro        DataGroup = "CADASTRO"
	GroupContas          DataGroup = "CONTAS"
	GroupCartaoDeCredito DataGroup = "CARTAO_DE_CREDITO"
	GroupInvestimentos   DataGroup = "INVESTIMENTOS"
)

type groupInfo struct {
	label       string
	permissions []Permission
}

var groups = map[DataGroup]groupInfo{
	GroupCadastro: {"Dados cadastrais", []Permission{CustomersPersonalIdentificationsRead}},
	GroupContas: {"Saldos, limites e extratos de contas", []Permission{
		AccountsRead, AccountsBalancesRead, AccountsTransactionsRead, AccountsOverdraftLimitsRead,
	}},
	GroupCartaoDeCredito: {"Limites, faturas e transações de cartão de crédito", []Permission{
		CreditCardsAccountsRead, CreditCardsAccountsLimitsRead, CreditCardsAccountsTransactionsRead,
		CreditCardsAccountsBillsRead, CreditCardsAccountsBillsTransactions,
	}},
	GroupInvestimentos: {"Renda fixa bancária e de crédito, Tesouro Direto, fundos e renda variável", []Permission{
		BankFixedIncomesRead, CreditFixedIncomesRead, FundsRead, VariableIncomesRead, TreasureTitlesRead,
	}},
}

// ParseDataGroup valida o nome do agrupamento.
func ParseDataGroup(s string) (DataGroup, bool) {
	_, ok := groups[DataGroup(s)]
	return DataGroup(s), ok
}

func (g DataGroup) Label() string             { return groups[g].label }
func (g DataGroup) Permissions() []Permission { return slices.Clone(groups[g].permissions) }

// ErrNoDataGroup: o usuário precisa escolher ao menos um agrupamento.
var ErrNoDataGroup = errors.New("Selecione ao menos um agrupamento de dados")

// PermissionsFor expande os grupos para o conjunto (ordenado, sem repetição) enviado à transmissora.
func PermissionsFor(gs []DataGroup) (PermissionSet, error) {
	if len(gs) == 0 {
		return nil, ErrNoDataGroup
	}
	set := PermissionSet{ResourcesRead}
	for _, g := range gs {
		set = append(set, groups[g].permissions...)
	}
	return NewPermissionSet(set...), nil
}

// PermissionSet é um conjunto ordenado e sem repetição de permissões.
type PermissionSet []Permission

func NewPermissionSet(ps ...Permission) PermissionSet {
	out := slices.Clone(ps)
	slices.Sort(out)
	return slices.Compact(out)
}

func (s PermissionSet) Has(p Permission) bool { return slices.Contains(s, p) }

func (s PermissionSet) Strings() []string {
	out := make([]string, len(s))
	for i, p := range s {
		out[i] = string(p)
	}
	return out
}
