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
	ID     string `xml:"AcctSvcrRef"`
	Amount struct {
		Currency string `xml:"Ccy,attr"`
		Value    string `xml:",chardata"`
	} `xml:"Amt"`
	Side     string   `xml:"CdtDbtInd"`
	Booking  camtDate `xml:"BookgDt"`
	Value    camtDate `xml:"ValDt"`
	Status   string   `xml:"Sts>Cd"`
	EndToEnd string   `xml:"NtryDtls>TxDtls>Refs>EndToEndId"`
}

func parseXML(reader io.Reader, profile Profile, accept func(domain.Evidence, error) error) error {
	if profile.AccountRef == "" {
		return errors.New("camt.053 requires a configured account identifier")
	}
	tokens := &xmlTokens{decoder: xml.NewDecoder(reader)}
	decoder := xml.NewTokenDecoder(tokens)
	root, account := false, ""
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
			if current == "Document/BkToCstmrStmt/Stmt" && v.Name.Local == "Ntry" {
				if strings.TrimSpace(account) != profile.AccountRef {
					return errors.New("statement account does not match configured account")
				}
				var entry camtEntry
				if err := decoder.DecodeElement(&entry, &v); err != nil {
					return errors.New("invalid camt.053 entry")
				}
				if err := accept(camtEvidence(entry)); err != nil {
					return err
				}
				continue
			}
			path = append(path, v.Name.Local)
		case xml.EndElement:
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
