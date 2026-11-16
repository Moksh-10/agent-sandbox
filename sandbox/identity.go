package sandbox

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// MailboxMagic is the eight-byte header the child checks before trusting a
// fork mailbox page (boxd's FORK_PHASE / magic). See
// https://boxd.sh/blog/every-clone-wakes-up-confused/
const MailboxMagic = "SBFRK001"

// ForkMailbox is everything a child must learn about itself before it runs
// any work: it woke up believing it was the parent.
type ForkMailbox struct {
	Magic    string    `json:"magic"`
	ParentID string    `json:"parent_id"`
	ChildID  string    `json:"child_id"`
	Hostname string    `json:"hostname"`
	Entropy  string    `json:"entropy"` // 64 bytes hex-encoded
	ForkedAt time.Time `json:"forked_at"`
}

// NewMailbox builds a mailbox the host fills before the child resumes.
func NewMailbox(parentID, childID string) (ForkMailbox, error) {
	var ent [64]byte
	if _, err := rand.Read(ent[:]); err != nil {
		return ForkMailbox{}, err
	}
	host := "sb-" + childID
	if len(host) > 63 {
		host = host[:63]
	}
	return ForkMailbox{
		Magic:    MailboxMagic,
		ParentID: parentID,
		ChildID:  childID,
		Hostname: host,
		Entropy:  hex.EncodeToString(ent[:]),
		ForkedAt: time.Now().UTC(),
	}, nil
}

// Identity is what the worker believes about itself after repair.
type Identity struct {
	SandboxID string
	ParentID  string // empty if not a fork
	Hostname  string
	// Seed is derived from host entropy; used for any non-crypto "random"
	// the learning code needs so two forks never share a stream.
	Seed []byte
	At   time.Time
}

// Repair applies the mailbox: verify magic, reseed first (highest value line
// in the boxd post), then take on the new name. Returns the repaired identity
// or an error if the mailbox is stale / wrong.
func Repair(mbox ForkMailbox) (Identity, error) {
	if mbox.Magic != MailboxMagic {
		return Identity{}, fmt.Errorf("sandbox: bad fork mailbox magic %q", mbox.Magic)
	}
	if mbox.ChildID == "" || mbox.ParentID == "" {
		return Identity{}, fmt.Errorf("sandbox: mailbox missing parent/child id")
	}
	raw, err := hex.DecodeString(mbox.Entropy)
	if err != nil || len(raw) < 32 {
		return Identity{}, fmt.Errorf("sandbox: mailbox entropy missing or short")
	}
	// Mix host entropy into a seed before anything else runs. Two children
	// that shared the parent's memory must not keep producing the same
	// "random" values.
	sum := sha256.Sum256(append([]byte("sb-agent-fork-reseed:"), raw...))
	return Identity{
		SandboxID: mbox.ChildID,
		ParentID:  mbox.ParentID,
		Hostname:  mbox.Hostname,
		Seed:      sum[:],
		At:        time.Now().UTC(),
	}, nil
}

// Encode / Decode helpers for shipping the mailbox on the wire.
func (m ForkMailbox) Encode() ([]byte, error) { return json.Marshal(m) }

func DecodeMailbox(b []byte) (ForkMailbox, error) {
	var m ForkMailbox
	err := json.Unmarshal(b, &m)
	return m, err
}
