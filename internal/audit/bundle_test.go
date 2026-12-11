package audit

import (
	"archive/zip"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"
)

func TestBundleCheckpointTamperAndMissingFiles(t *testing.T) {
	snapshot := []byte(`{"period":1,"cutoff":1,"matches":[{"id":1}],"imports":[{"id":1,"account_id":1,"audit_seq":1,"digest":"0000000000000000000000000000000000000000000000000000000000000000"}],"evidence":[{"id":1,"account_id":1,"import_id":1,"audit_seq":1,"currency":"USD"},{"id":2,"account_id":1,"import_id":1,"audit_seq":1,"currency":"USD"}],"allocations":[{"match_id":1,"evidence_id":1,"side":"left","units":"12"},{"match_id":1,"evidence_id":2,"side":"right","units":"12"}]}`)
	snapshotDigest, err := DigestJSON(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	first := Event{Sequence: 1, UnixMicro: 999, Action: "import.confirmed", Payload: []byte("{}"), Previous: make([]byte, 32)}
	first.Hash = Hash(first)
	last := Event{Sequence: 2, UnixMicro: 1000, Action: "period.closed", Payload: []byte(fmt.Sprintf(`{"period":1,"cutoff":1,"snapshot_sha256":%q}`, snapshotDigest)), Previous: first.Hash}
	last.Hash = Hash(last)
	checkpoint := Checkpoint{2, hex.EncodeToString(last.Hash)}
	var data bytes.Buffer
	if err := Export(&data, snapshot, []Event{first, last}, checkpoint); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyBundle(bytes.NewReader(data.Bytes()), int64(data.Len()), checkpoint.Hash); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyBundle(bytes.NewReader(data.Bytes()), int64(data.Len()), "invalid"); err == nil {
		t.Fatal("incorrect external checkpoint accepted")
	}
	if err := exportBundle(io.Discard, snapshot, []Event{first, last}, checkpoint, len(snapshot)+100); !errors.Is(err, ErrBundleLimit) {
		t.Fatal("producer accepted contents above its expanded limit", err)
	}
	for _, omit := range []bool{false, true} {
		original, _ := zip.NewReader(bytes.NewReader(data.Bytes()), int64(data.Len()))
		var tampered bytes.Buffer
		writer := zip.NewWriter(&tampered)
		for _, file := range original.File {
			if omit && file.Name == "audit.json" {
				continue
			}
			copyFile, _ := writer.Create(file.Name)
			reader, _ := file.Open()
			if _, err := io.Copy(copyFile, reader); err != nil {
				t.Fatal(err)
			}
			reader.Close()
			if !omit && file.Name == "snapshot.json" {
				copyFile.Write([]byte(" "))
			}
		}
		writer.Close()
		if _, err := VerifyBundle(bytes.NewReader(tampered.Bytes()), int64(tampered.Len()), ""); err == nil {
			t.Fatal("altered bundle accepted")
		}
	}
	t.Run("report must match the anchored snapshot", func(t *testing.T) {
		original, err := zip.NewReader(bytes.NewReader(data.Bytes()), int64(data.Len()))
		if err != nil {
			t.Fatal(err)
		}
		claimedReport := []byte("A report that does not describe the verified close.")
		var altered bytes.Buffer
		writer := zip.NewWriter(&altered)
		for _, file := range original.File {
			reader, err := file.Open()
			if err != nil {
				t.Fatal(err)
			}
			raw, err := io.ReadAll(reader)
			reader.Close()
			if err != nil {
				t.Fatal(err)
			}
			switch file.Name {
			case "close-report.txt":
				raw = claimedReport
			case "manifest.json":
				var rewritten manifest
				if err := json.Unmarshal(raw, &rewritten); err != nil {
					t.Fatal(err)
				}
				rewritten.SHA256["close-report.txt"] = digest(claimedReport)
				raw, err = json.Marshal(rewritten)
				if err != nil {
					t.Fatal(err)
				}
			}
			part, err := writer.Create(file.Name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := part.Write(raw); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyBundle(bytes.NewReader(altered.Bytes()), int64(altered.Len()), checkpoint.Hash); err == nil {
			t.Fatal("verifier accepted a different report with the same trusted checkpoint")
		}
	})
}
