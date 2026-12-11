package audit

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"sort"
)

const MaxBundle = 80 << 20

var ErrBundleLimit = errors.New("close evidence exceeds the 80 MiB bundle limit")

type manifest struct {
	Version    int
	Checkpoint Checkpoint
	SHA256     map[string]string
}
type snapshotModel struct {
	Period  int64 `json:"period"`
	Cutoff  int64 `json:"cutoff"`
	Matches []struct {
		ID int64 `json:"id"`
	} `json:"matches"`
	Imports []struct {
		ID       int64  `json:"id"`
		Account  int64  `json:"account_id"`
		Sequence int64  `json:"audit_seq"`
		Digest   string `json:"digest"`
	} `json:"imports"`
	Evidence []struct {
		ID       int64  `json:"id"`
		Import   int64  `json:"import_id"`
		Account  int64  `json:"account_id"`
		Sequence int64  `json:"audit_seq"`
		Currency string `json:"currency"`
	} `json:"evidence"`

	Allocations []struct {
		Match    int64  `json:"match_id"`
		Evidence int64  `json:"evidence_id"`
		Side     string `json:"side"`
		Units    string `json:"units"`
	} `json:"allocations"`
}

func digest(raw []byte) string { sum := sha256.Sum256(raw); return hex.EncodeToString(sum[:]) }

func DigestJSON(raw []byte) (string, error) {
	var decoded any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&decoded); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(decoded)
	if err != nil {
		return "", err
	}
	return digest(encoded), nil
}

func Export(output io.Writer, snapshot []byte, events []Event, head Checkpoint) error {
	return exportBundle(output, snapshot, events, head, MaxBundle)
}

func closeReport(model snapshotModel, head Checkpoint) []byte {
	return []byte(fmt.Sprintf("Payment Reconciliation Workbench\nClose period %d\nEvidence cutoff %d\nAudit checkpoint %s\n", model.Period, model.Cutoff, head.Hash))
}

type bundleWriter struct {
	output    io.Writer
	remaining int
}

func (w *bundleWriter) Write(data []byte) (int, error) {
	if len(data) > w.remaining {
		return 0, ErrBundleLimit
	}
	n, err := w.output.Write(data)
	w.remaining -= n
	return n, err
}

func exportBundle(output io.Writer, snapshot []byte, events []Event, head Checkpoint, limit int) error {
	if len(snapshot) > limit {
		return ErrBundleLimit
	}
	if err := Verify(events, head); err != nil {
		return err
	}
	model, err := checkSnapshot(snapshot, events)
	if err != nil {
		return err
	}
	chain, err := json.Marshal(events)
	if err != nil {
		return err
	}
	data := map[string][]byte{"snapshot.json": snapshot, "audit.json": chain, "close-report.txt": closeReport(model, head)}
	m := manifest{Version: 1, Checkpoint: head, SHA256: map[string]string{}}
	for name, body := range data {
		m.SHA256[name] = digest(body)
	}
	data["manifest.json"], err = json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	writer := zip.NewWriter(&bundleWriter{output: output, remaining: limit})
	names := make([]string, 0, len(data))
	remaining := limit
	for name, file := range data {
		remaining -= len(file)
		if remaining < 0 {
			return ErrBundleLimit
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		file, err := writer.Create(name)
		if err != nil {
			return err
		}
		if _, err := file.Write(data[name]); err != nil {
			return err
		}
	}
	return writer.Close()
}

func VerifyBundle(reader io.ReaderAt, size int64, external string) (Checkpoint, error) {
	var m manifest
	if size <= 0 || size > MaxBundle {
		return m.Checkpoint, ErrBundleLimit
	}
	z, err := zip.NewReader(reader, size)
	if err != nil {
		return m.Checkpoint, err
	}
	permitted := map[string]bool{"manifest.json": true, "audit.json": true, "snapshot.json": true, "close-report.txt": true}
	if len(z.File) != len(permitted) {
		return m.Checkpoint, errors.New("bundle file count differs from the manifest format")
	}
	files := map[string][]byte{}
	remaining := int64(MaxBundle)
	for _, entry := range z.File {
		if !permitted[entry.Name] {
			return m.Checkpoint, errors.New("unknown or duplicate file")
		}
		delete(permitted, entry.Name)
		if entry.UncompressedSize64 > uint64(remaining) {
			return m.Checkpoint, ErrBundleLimit
		}
		file, err := entry.Open()
		if err != nil {
			return m.Checkpoint, err
		}
		raw, readErr := io.ReadAll(io.LimitReader(file, remaining+1))
		file.Close()
		if readErr != nil {
			return m.Checkpoint, readErr
		}
		remaining -= int64(len(raw))
		if remaining < 0 {
			return m.Checkpoint, ErrBundleLimit
		}
		files[entry.Name] = raw
	}
	if err := json.Unmarshal(files["manifest.json"], &m); err != nil {
		return m.Checkpoint, err
	}
	if m.Version != 1 || len(m.SHA256) != 3 {
		return m.Checkpoint, errors.New("unsupported manifest")
	}
	if external != "" && external != m.Checkpoint.Hash {
		return m.Checkpoint, errors.New("external checkpoint does not match")
	}
	for _, name := range []string{"audit.json", "snapshot.json", "close-report.txt"} {
		if m.SHA256[name] != digest(files[name]) {
			return m.Checkpoint, fmt.Errorf("checksum mismatch for %s", name)
		}
	}
	var events []Event
	if err := json.Unmarshal(files["audit.json"], &events); err != nil {
		return m.Checkpoint, err
	}
	if err := Verify(events, m.Checkpoint); err != nil {
		return m.Checkpoint, err
	}
	model, err := checkSnapshot(files["snapshot.json"], events)
	if err != nil {
		return m.Checkpoint, err
	}
	if !bytes.Equal(files["close-report.txt"], closeReport(model, m.Checkpoint)) {
		return m.Checkpoint, errors.New("close report differs from the verified snapshot and checkpoint")
	}
	return m.Checkpoint, nil
}

func checkSnapshot(raw []byte, events []Event) (snapshotModel, error) {
	var s snapshotModel
	if err := json.Unmarshal(raw, &s); err != nil {
		return s, err
	}
	if len(events) == 0 {
		return s, errors.New("missing close audit record")
	}
	last := events[len(events)-1]
	var detail struct {
		Period int64
		Cutoff int64
		Digest string `json:"snapshot_sha256"`
	}
	if last.Action != "period.closed" || json.Unmarshal(last.Payload, &detail) != nil || detail.Period != s.Period || detail.Cutoff != s.Cutoff || last.Sequence != s.Cutoff+1 {
		return s, errors.New("snapshot is disconnected from the close decision")
	}
	hash, err := DigestJSON(raw)
	if err != nil || hash != detail.Digest {
		return s, errors.New("snapshot digest differs from close decision")
	}
	type provenance struct{ account, seq int64 }
	imports := map[int64]provenance{}
	for _, source := range s.Imports {
		_, found := imports[source.ID]
		hash, err := hex.DecodeString(source.Digest)
		if found || source.ID < 1 || source.Account < 1 || source.Sequence < 1 || source.Sequence > s.Cutoff || err != nil || len(hash) != sha256.Size {
			return s, errors.New("invalid source digest or import provenance")
		}
		imports[source.ID] = provenance{source.Account, source.Sequence}
	}
	evidence := make(map[int64]string)
	for _, row := range s.Evidence {
		source, found := imports[row.Import]
		if !found || source.account != row.Account || source.seq != row.Sequence || row.ID < 1 || evidence[row.ID] != "" || row.Currency == "" {
			return s, errors.New("invalid evidence provenance")
		}
		evidence[row.ID] = row.Currency
	}
	type sum struct {
		left, right           *big.Int
		leftCount, rightCount int
		currency              string
		seen                  map[int64]bool
	}
	matches := make(map[int64]*sum)
	for _, match := range s.Matches {
		if match.ID < 1 || matches[match.ID] != nil {
			return s, errors.New("invalid match identity")
		}
		matches[match.ID] = &sum{left: new(big.Int), right: new(big.Int), seen: map[int64]bool{}}
	}

	for _, leg := range s.Allocations {
		m, ok := matches[leg.Match]
		currency := evidence[leg.Evidence]
		if !ok || currency == "" || (m.currency != "" && m.currency != currency) || m.seen[leg.Evidence] {
			return s, errors.New("allocation does not identify unique matching evidence")
		}
		m.seen[leg.Evidence] = true
		m.currency = currency
		units, ok := new(big.Int).SetString(leg.Units, 10)
		if !ok || units.Sign() == 0 || !units.IsInt64() {
			return s, errors.New("invalid allocation amount")
		}
		switch leg.Side {
		case "left":
			m.left.Add(m.left, units)
			m.leftCount++
		case "right":
			m.right.Add(m.right, units)
			m.rightCount++
		default:
			return s, errors.New("invalid allocation side")
		}
	}
	for _, m := range matches {
		if m.leftCount == 0 || m.rightCount == 0 || m.left.Cmp(m.right) != 0 {
			return s, errors.New("unbalanced match")
		}
	}
	return s, nil
}
