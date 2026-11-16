package sandbox

import (
	"encoding/binary"
	"fmt"
	"time"
)

// Trigger opcodes — 1 byte code + 7 byte payload, 8 bytes total, matching the
// boxd PIO trigger shape (https://boxd.sh/blog/my-kernel-snitches/).
const (
	TriggerListenBefore uint8 = 1
	TriggerListenAfter  uint8 = 2
	TriggerBind         uint8 = 3
)

// Trigger is the 8-byte host-visible event. We do not trust the guest's word;
// in this learning repo the worker observes sockets and builds the trigger
// itself (stand-in for a patched listen()).
type Trigger struct {
	Code uint8
	Port uint16
	Addr [4]byte // IPv4
}

// Encode packs the trigger into 8 bytes (code + port + addr).
func (t Trigger) Encode() [8]byte {
	var b [8]byte
	b[0] = t.Code
	binary.LittleEndian.PutUint16(b[1:3], t.Port)
	copy(b[3:7], t.Addr[:])
	return b
}

// DecodeTrigger reconstructs a Trigger from 8 bytes.
func DecodeTrigger(b [8]byte) Trigger {
	var t Trigger
	t.Code = b[0]
	t.Port = binary.LittleEndian.Uint16(b[1:3])
	copy(t.Addr[:], b[3:7])
	return t
}

// PortListen is the host-side event after a successful listen/bind observation.
type PortListen struct {
	SandboxID string    `json:"sandbox_id"`
	Port      uint16    `json:"port"`
	Addr      string    `json:"addr"`
	Phase     string    `json:"phase"` // before | after | bind
	At        time.Time `json:"at"`
}

func PhaseName(code uint8) string {
	switch code {
	case TriggerListenBefore:
		return "before"
	case TriggerListenAfter:
		return "after"
	case TriggerBind:
		return "bind"
	default:
		return fmt.Sprintf("code_%d", code)
	}
}

func FormatIPv4(addr [4]byte) string {
	return fmt.Sprintf("%d.%d.%d.%d", addr[0], addr[1], addr[2], addr[3])
}
