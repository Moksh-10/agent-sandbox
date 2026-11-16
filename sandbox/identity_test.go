package sandbox

import (
	"bytes"
	"testing"
)

func TestRepairReseedsAndRenames(t *testing.T) {
	m1, err := NewMailbox("parent", "child-a")
	if err != nil {
		t.Fatal(err)
	}
	m2, err := NewMailbox("parent", "child-b")
	if err != nil {
		t.Fatal(err)
	}
	a, err := Repair(m1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Repair(m2)
	if err != nil {
		t.Fatal(err)
	}
	if a.SandboxID != "child-a" || a.ParentID != "parent" {
		t.Fatalf("identity a: %+v", a)
	}
	if bytes.Equal(a.Seed, b.Seed) {
		t.Fatal("two children must not share seed")
	}
	if a.Hostname == "" || a.Hostname == b.Hostname && a.SandboxID == b.SandboxID {
		t.Fatal("hostname should reflect child")
	}
}

func TestRepairRejectsBadMagic(t *testing.T) {
	m, _ := NewMailbox("p", "c")
	m.Magic = "NOPE"
	if _, err := Repair(m); err == nil {
		t.Fatal("expected error")
	}
}

func TestTriggerRoundTrip(t *testing.T) {
	t0 := Trigger{Code: TriggerListenAfter, Port: 8080, Addr: [4]byte{127, 0, 0, 1}}
	enc := t0.Encode()
	if len(enc) != 8 {
		t.Fatal(len(enc))
	}
	got := DecodeTrigger(enc)
	if got.Code != t0.Code || got.Port != t0.Port || got.Addr != t0.Addr {
		t.Fatalf("%+v vs %+v", got, t0)
	}
}
