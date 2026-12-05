package redisx

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
)

func TestOpenFailsFast(t *testing.T) {
	if _, err := Open(context.Background(), ""); err == nil {
		t.Fatal("empty url accepted")
	}
	if _, err := Open(context.Background(), "redis://127.0.0.1:1/0"); err == nil {
		t.Fatal("unreachable redis accepted")
	}
}

func TestPing(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb, err := Open(context.Background(), "redis://"+mr.Addr()+"/0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	if err := Ping(context.Background(), rdb); err != nil {
		t.Fatal(err)
	}
	mr.Close()
	if err := Ping(context.Background(), rdb); err == nil {
		t.Fatal("ping succeeded against a dead redis")
	}
}
