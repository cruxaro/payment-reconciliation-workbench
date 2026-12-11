// Package audit defines the portable audit encoding and close evidence verifier.
package audit

import (
	"bytes"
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

// Chain verifies one immutable event at a time against a fixed checkpoint.
type Chain struct {
	sequence int64
	previous [sha256.Size]byte
}

func (c *Chain) Add(e Event) error {
	if e.Sequence != c.sequence+1 || !bytes.Equal(e.Previous, c.previous[:]) || !json.Valid(e.Payload) || !bytes.Equal(e.Hash, Hash(e)) {
		return fmt.Errorf("audit verification failed at sequence %d", c.sequence+1)
	}
	c.sequence++
	copy(c.previous[:], e.Hash)
	return nil
}
func (c *Chain) Finish(head Checkpoint) error {
	if head.Sequence != c.sequence || head.Hash != hex.EncodeToString(c.previous[:]) {
		return errors.New("checkpoint does not match audit chain")
	}
	return nil
}
func Verify(events []Event, checkpoint Checkpoint) error {
	var chain Chain
	for _, e := range events {
		if err := chain.Add(e); err != nil {
			return err
		}
	}
	return chain.Finish(checkpoint)
}
