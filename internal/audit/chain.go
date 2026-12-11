// Package audit defines the portable audit encoding and close evidence verifier.
package audit

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

type Event struct {
	Sequence  int64
	UnixMicro int64
	Actor     int64
	Action    string
	Payload   []byte
	Previous  []byte
	Hash      []byte
}

func Hash(e Event) []byte {
	h := sha256.New()
	h.Write([]byte("Payment Reconciliation Workbench audit v1\x00"))
	for _, value := range []int64{e.Sequence, e.UnixMicro, e.Actor} {
		h.Write(binary.BigEndian.AppendUint64(nil, uint64(value)))
	}
	for _, field := range [][]byte{[]byte(e.Action), e.Payload, e.Previous} {
		h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(field))))
		h.Write(field)
	}
	return h.Sum(nil)
}

type Checkpoint struct {
	Sequence int64
	Hash     string
}

func Verify(events []Event, checkpoint Checkpoint) error {
	previous := make([]byte, sha256.Size)
	if int64(len(events)) != checkpoint.Sequence {
		return errors.New("checkpoint sequence differs from chain length")
	}
	for index, event := range events {
		if event.Sequence != int64(index+1) || hex.EncodeToString(event.Previous) != hex.EncodeToString(previous) ||
			!json.Valid(event.Payload) || hex.EncodeToString(event.Hash) != hex.EncodeToString(Hash(event)) {
			return fmt.Errorf("audit verification failed at sequence %d", event.Sequence)
		}
		previous = event.Hash
	}
	if hex.EncodeToString(previous) != checkpoint.Hash {
		return errors.New("checkpoint hash does not match audit chain")
	}
	return nil
}
