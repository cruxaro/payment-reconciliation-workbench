package ingestion

import (
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/money"
)

const camtNamespace = "urn:iso:std:iso:20022:tech:xsd:camt.053.001.08"

type xmlTokens struct {
	decoder *xml.Decoder
	depth   int
}

func (x *xmlTokens) Token() (xml.Token, error) {
	token, err := x.decoder.Token()
	if err != nil {
		return nil, err
	}
	switch v := token.(type) {
	case xml.StartElement:
		x.depth++
		if x.depth > 32 || v.Name.Space != camtNamespace {
			return nil, errors.New("unsupported XML namespace or depth")
		}
	case xml.EndElement:
		x.depth--
	case xml.Directive:
		return nil, errors.New("XML directives are disabled")
	case xml.ProcInst:
		if v.Target != "xml" || x.depth != 0 {
			return nil, errors.New("XML processing instructions are disabled")
		}
	}
	return token, nil
}

type camtDate struct {
	Date     string `xml:"Dt"`
	DateTime string `xml:"DtTm"`
}

func (d camtDate) value() string {
	if d.DateTime != "" {
		return d.DateTime
	}
	return d.Date
}

type camtEntry struct {
	ID       string     `xml:"AcctSvcrRef"`
	Amount   camtAmount `xml:"Amt"`
	Side     string     `xml:"CdtDbtInd"`
	Booking  camtDate   `xml:"BookgDt"`
	Value    camtDate   `xml:"ValDt"`
	Status   string     `xml:"Sts>Cd"`
	EndToEnd string     `xml:"NtryDtls>TxDtls>Refs>EndToEndId"`
}

func parseXML(reader io.Reader, profile Profile, accept func(domain.Evidence, error) error, report func(StatementBalance)) error {
	if profile.AccountRef == "" {
		return errors.New("camt.053 requires a configured account identifier")
	}
	tokens := &xmlTokens{decoder: xml.NewDecoder(reader)}
	decoder := xml.NewTokenDecoder(tokens)
	root, account := false, ""
	var page bool
	var statement int
	var control camtControl
	const statementPath = "Document/BkToCstmrStmt/Stmt"
	var path []string
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errors.New("invalid or unsupported camt.053 XML")
		}
		switch v := token.(type) {
		case xml.StartElement:
			if len(path) == 0 {
				if root || v.Name.Local != "Document" {
					return errors.New("expected a camt.053 V08 Document")
				}
				root = true
			}
			current := strings.Join(path, "/")
			if current == "Document/BkToCstmrStmt" && v.Name.Local == "Stmt" {
				account = ""
				statement++
				if statement > 250 {
					return errors.New("camt.053 exceeds the 250 statement limit")
				}
				control = camtControl{partial: page, seen: make(map[string]bool)}
			}
			if (current == "Document/BkToCstmrStmt/GrpHdr" && v.Name.Local == "MsgPgntn") ||
				(current == statementPath && v.Name.Local == "StmtPgntn") {
				var pagination struct {
					Number string `xml:"PgNb"`
					Last   string `xml:"LastPgInd"`
				}
				if err := decoder.DecodeElement(&pagination, &v); err != nil {
					return errors.New("invalid camt.053 pagination")
				}
				last := strings.TrimSpace(pagination.Last)
				partial := strings.TrimSpace(pagination.Number) != "1" || (last != "true" && last != "1")
				if current == statementPath {
					control.partial = control.partial || partial
				} else {
					page = page || partial
				}
				continue
			}
			if current == statementPath && v.Name.Local == "Bal" {
				var balance camtBalance
				if err := decoder.DecodeElement(&balance, &v); err != nil {
					return errors.New("invalid camt.053 balance")
				}
				control.add(balance)
				continue
			}
			if current == "Document/BkToCstmrStmt/Stmt/Acct/Id" && (v.Name.Local == "IBAN" || v.Name.Local == "Othr") {
				if v.Name.Local == "IBAN" {
					if err := decoder.DecodeElement(&account, &v); err != nil {
						return errors.New("invalid statement account")
					}
				} else {
					var other struct {
						ID string `xml:"Id"`
					}
					if err := decoder.DecodeElement(&other, &v); err != nil {
						return errors.New("invalid statement account")
					}
					account = other.ID
				}
				continue
			}
			if current == statementPath && v.Name.Local == "Ntry" {
				if strings.TrimSpace(account) != profile.AccountRef {
					return errors.New("statement account does not match configured account")
				}
				var entry camtEntry
				if err := decoder.DecodeElement(&entry, &v); err != nil {
					return errors.New("invalid camt.053 entry")
				}
				item, err := camtEvidence(entry)
				control.observe(item, err)
				if err := accept(item, err); err != nil {
					return err
				}
				continue
			}
			path = append(path, v.Name.Local)
		case xml.EndElement:
			if len(path) == 3 && path[0] == "Document" && path[1] == "BkToCstmrStmt" && path[2] == "Stmt" {
				if strings.TrimSpace(account) != profile.AccountRef {
					return errors.New("statement account does not match configured account")
				}
				report(control.finish(statement))
			}
			path = path[:len(path)-1]
		}
	}
	if !root {
		return errors.New("missing camt.053 document")
	}
	return nil
}

func camtEvidence(entry camtEntry) (e domain.Evidence, err error) {
	e.SourceID, e.Currency = Ref(entry.ID), entry.Amount.Currency
	e.Reference = Ref(entry.EndToEnd)
	if e.Reference == "NOTPROVIDED" {
		e.Reference = ""
	}
	e.Effective, err = stamp(entry.Booking.value(), "", time.UTC)
	if err != nil {
		return e, err
	}
	if value := entry.Value.value(); value != "" {
		date, err := stamp(value, "", time.UTC)
		if err != nil {
			return e, err
		}
		e.ValueDate = &date
	}
	e.Net, err = money.Parse(e.Currency, entry.Amount.Value)
	if err != nil || e.Net <= 0 {
		return e, errors.New("invalid camt.053 entry amount")
	}
	switch entry.Side {
	case "CRDT":
	case "DBIT":
		e.Net = -e.Net
	default:
		return e, errors.New("invalid camt.053 credit/debit indicator")
	}
	e.Gross, e.Category = e.Net, bankCategory(e.Net)
	if entry.Status != "BOOK" {
		e.Category = "unsupported"
		e.SourceCategory = "camt_nonbooked"
	}
	return e, nil
}
