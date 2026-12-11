package ingestion

import (
	"math/big"
	"strings"
	"time"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/money"
)

type StatementBalance struct {
	Statement  int
	Status     string
	Reason     string `json:",omitempty"`
	Currency   string `json:",omitempty"`
	Opening    string `json:",omitempty"`
	Movement   string `json:",omitempty"`
	Closing    string `json:",omitempty"`
	Difference string `json:",omitempty"`
}

type camtAmount struct {
	Currency string `xml:"Ccy,attr"`
	Value    string `xml:",chardata"`
}

type camtBalance struct {
	Type    string     `xml:"Tp>CdOrPrtry>Cd"`
	SubType string     `xml:"Tp>SubTp>Cd"`
	Amount  camtAmount `xml:"Amt"`
	Side    string     `xml:"CdtDbtInd"`
	Date    camtDate   `xml:"Dt"`
}

type camtControl struct {
	opening, closing *camtBalance
	currency         string
	movement         big.Int
	seen             map[string]bool
	partial, invalid bool
}

func (c *camtControl) add(b camtBalance) {
	if b.Type != "OPBD" && b.Type != "CLBD" {
		return
	}
	if b.SubType != "" {
		c.partial = true
		return
	}
	target := &c.opening
	if b.Type == "CLBD" {
		target = &c.closing
	}
	if *target != nil {
		c.invalid = true
		return
	}
	*target = &b
}

func (c *camtControl) observe(e domain.Evidence, err error) {
	if err != nil || (e.Category != "bank_credit" && e.Category != "bank_debit") {
		c.invalid = true
		return
	}
	if c.currency == "" {
		c.currency = e.Currency
	}
	if c.currency != e.Currency || (e.SourceID != "" && c.seen[e.SourceID]) {
		c.invalid = true
	}
	if e.SourceID != "" {
		c.seen[e.SourceID] = true
	}
	c.movement.Add(&c.movement, big.NewInt(e.Net))
}

func signedBalance(b camtBalance) (int64, time.Time, bool) {
	amount, err := money.Parse(b.Amount.Currency, strings.TrimSpace(b.Amount.Value))
	date, dateErr := stamp(b.Date.value(), "", time.UTC)
	if err != nil || amount < 0 || dateErr != nil {
		return 0, date, false
	}
	switch b.Side {
	case "CRDT":
		return amount, date, true
	case "DBIT":
		return -amount, date, true
	default:
		return 0, date, false
	}
}

func (c *camtControl) finish(statement int) StatementBalance {
	result := StatementBalance{Statement: statement, Status: "unverified"}
	switch {
	case c.partial:
		result.Reason = "A whole, non-paginated statement is required to check booked balances."
	case c.opening == nil && c.closing == nil:
		result.Status = "missing"
		result.Reason = "Opening and closing booked balances were not supplied."
	case c.opening == nil || c.closing == nil:
		result.Reason = "Both opening and closing booked balances are required."
	case c.invalid:
		result.Reason = "Repeated balances, repeated entry identifiers, invalid entries or mixed currencies prevent comparison."
	default:
		opening, from, openOK := signedBalance(*c.opening)
		closing, to, closeOK := signedBalance(*c.closing)
		currency := c.opening.Amount.Currency
		if !openOK || !closeOK || to.Before(from) || c.closing.Amount.Currency != currency || (c.currency != "" && c.currency != currency) {
			result.Reason = "Booked balance dates, amounts, directions or currencies are incompatible."
			return result
		}
		difference := new(big.Int).Sub(big.NewInt(closing), big.NewInt(opening))
		difference.Sub(difference, &c.movement)
		result.Currency = currency
		result.Opening = big.NewInt(opening).String()
		result.Closing = big.NewInt(closing).String()
		result.Movement = c.movement.String()
		result.Difference = difference.String()
		result.Status = "verified"
		if difference.Sign() != 0 {
			result.Status = "mismatch"
			result.Reason = "The reported closing balance differs from opening balance plus booked movements."
		}
	}
	return result
}
