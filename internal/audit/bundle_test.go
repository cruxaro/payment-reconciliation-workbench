package audit

import (
	"archive/zip"
	"bytes"
	"encoding/hex"
	"fmt"
	"io"
	"testing"
)

func TestBundleCheckpointTamperAndMissingFiles(t *testing.T) {
	snapshot := []byte(`{"period":1,"cutoff":1,"matches":[{"id":1}],"imports":[{"id":1,"account_id":1,"audit_seq":1,"digest":"0000000000000000000000000000000000000000000000000000000000000000"}],"evidence":[{"id":1,"account_id":1,"import_id":1,"audit_seq":1,"currency":"USD"},{"id":2,"account_id":1,"import_id":1,"audit_seq":1,"currency":"USD"}],"allocations":[{"match_id":1,"evidence_id":1,"side":"left","units":"12"},{"match_id":1,"evidence_id":2,"side":"right","units":"12"}]}`)
	digest, err := DigestJSON(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	first := Event{Sequence: 1, UnixMicro: 999, Action: "import.confirmed", Payload: []byte("{}"), Previous: make([]byte, 32)}
	first.Hash = Hash(first)
	last := Event{Sequence: 2, UnixMicro: 1000, Action: "period.closed", Payload: []byte(fmt.Sprintf(`{"period":1,"cutoff":1,"snapshot_sha256":%q}`, digest)), Previous: first.Hash}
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
}
