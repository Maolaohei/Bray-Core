package splithttp_test

import (
	"testing"

	"github.com/xtls/xray-core/common"
	. "github.com/xtls/xray-core/transport/internet/splithttp"
)

func Test_regression_readzero(t *testing.T) {
	q := NewUploadQueue(10)
	q.Push(Packet{
		Payload: []byte("x"),
		Seq:     0,
	})
	buf := make([]byte, 20)
	n, err := q.Read(buf)
	common.Must(err)
	if n != 1 {
		t.Error("n=", n)
	}
}

func TestUploadQueueDeduplicatesRetriedSequence(t *testing.T) {
	q := NewUploadQueue(10)
	if err := q.Push(Packet{Payload: []byte("zero"), Seq: 0}); err != nil {
		t.Fatal(err)
	}
	// A retried POST after a lost response has the same sequence number.
	if err := q.Push(Packet{Payload: []byte("zero-dup"), Seq: 0}); err != nil {
		t.Fatal(err)
	}
	if err := q.Push(Packet{Payload: []byte("one"), Seq: 1}); err != nil {
		t.Fatal(err)
	}
	if err := q.Push(Packet{Payload: []byte("one-dup"), Seq: 1}); err != nil {
		t.Fatal(err)
	}

	b := make([]byte, 20)
	n, err := q.Read(b)
	common.Must(err)
	if got := string(b[:n]); got != "zero" {
		t.Fatalf("got %q, want zero", got)
	}
	n, err = q.Read(b)
	common.Must(err)
	if got := string(b[:n]); got != "one" {
		t.Fatalf("got %q, want one", got)
	}
	// A duplicate of an already consumed sequence must not appear again.
	if err := q.Push(Packet{Payload: []byte("zero-again"), Seq: 0}); err != nil {
		t.Fatal(err)
	}
}

func TestUploadQueueDeduplicatesOutOfOrderRetry(t *testing.T) {
	q := NewUploadQueue(10)
	// seq 1 arrives first and is parked in the heap.
	common.Must(q.Push(Packet{Payload: []byte("one"), Seq: 1}))
	common.Must(q.Push(Packet{Payload: []byte("one-dup"), Seq: 1}))
	common.Must(q.Push(Packet{Payload: []byte("zero"), Seq: 0}))

	b := make([]byte, 20)
	n, err := q.Read(b)
	common.Must(err)
	if got := string(b[:n]); got != "zero" {
		t.Fatalf("got %q, want zero", got)
	}
	n, err = q.Read(b)
	common.Must(err)
	if got := string(b[:n]); got != "one" {
		t.Fatalf("got %q, want one", got)
	}
}
