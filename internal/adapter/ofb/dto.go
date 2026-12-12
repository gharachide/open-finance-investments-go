package ofb

// DTOs das APIs do Open Finance Brasil. Campos desconhecidos são ignorados (compatibilidade evolutiva).

type envelope[T any] struct {
	Data  T `json:"data"`
	Links *struct {
		Self string `json:"self"`
		Next string `json:"next"`
	} `json:"links"`
}

type document struct {
	Identification string `json:"identification"`
	Rel            string `json:"rel"`
}

type loggedUser struct {
	Document document `json:"document"`
}

type consentRequest struct {
	Data struct {
		LoggedUser         loggedUser `json:"loggedUser"`
		Permissions        []string   `json:"permissions"`
		ExpirationDateTime string     `json:"expirationDateTime"`
	} `json:"data"`
}

type extendRequest struct {
	Data struct {
		ExpirationDateTime string     `json:"expirationDateTime"`
		LoggedUser         loggedUser `json:"loggedUser"`
	} `json:"data"`
}

type consentDTO struct {
	ConsentID          string   `json:"consentId"`
	Status             string   `json:"status"`
	Permissions        []string `json:"permissions"`
	ExpirationDateTime string   `json:"expirationDateTime"`
	Rejection          *struct {
		RejectedBy string `json:"rejectedBy"`
		Reason     struct {
			Code string `json:"code"`
		} `json:"reason"`
	} `json:"rejection"`
}

type amountDTO struct {
	Amount   string `json:"amount"`
	Currency string `json:"currency"`
}

type investmentSummaryDTO struct {
	BrandName      string `json:"brandName"`
	CompanyCnpj    string `json:"companyCnpj"`
	InvestmentType string `json:"investmentType"`
	InvestmentID   string `json:"investmentId"`
}

type investmentDetailDTO struct {
	InvestmentID                string `json:"investmentId"`
	InvestmentType              string `json:"investmentType"`
	ProductName                 string `json:"productName"`
	IssuerInstitutionCnpjNumber string `json:"issuerInstitutionCnpjNumber"`
	IssuerName                  string `json:"issuerName"`
	Remuneration                struct {
		Indexer                    string `json:"indexer"`
		PreFixedRate               string `json:"preFixedRate"`
		PostFixedIndexerPercentage string `json:"postFixedIndexerPercentage"`
	} `json:"remuneration"`
	PurchaseDate string `json:"purchaseDate"`
	DueDate      string `json:"dueDate"`
}

type investmentBalanceDTO struct {
	ReferenceDate           string    `json:"referenceDate"`
	Quantity                string    `json:"quantity"`
	PurchaseUnitPrice       amountDTO `json:"purchaseUnitPrice"`
	GrossAmount             amountDTO `json:"grossAmount"`
	NetAmount               amountDTO `json:"netAmount"`
	IncomeTax               amountDTO `json:"incomeTax"`
	FinancialTransactionTax amountDTO `json:"financialTransactionTax"`
	BlockedBalance          amountDTO `json:"blockedBalance"`
}
