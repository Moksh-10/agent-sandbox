package dispatch

import (
	"testing"
	"time"

	"github.com/Moksh-10/agent-sandbox/sandbox"
)

func TestPortBookRecordAndList(t *testing.T) {
	b := NewPortBook()
	b.Record(sandbox.PortListen{SandboxID: "w1", Port: 8080, Addr: "127.0.0.1", Phase: "after", At: time.Now()})
	b.Record(sandbox.PortListen{SandboxID: "w1", Port: 8080, Addr: "127.0.0.1", Phase: "after", At: time.Now()})
	got := b.List("w1")
	if len(got) != 1 || got[0].Port != 8080 {
		t.Fatalf("%+v", got)
	}
}

func TestForkBook(t *testing.T) {
	f := NewForkBook()
	m, _ := sandbox.NewMailbox("parent", "child")
	f.Record("parent", "child", "/tmp/child", m)
	p, ok := f.ParentOf("child")
	if !ok || p != "parent" {
		t.Fatalf("parent %q ok=%v", p, ok)
	}
}
