package auth

import (
	"context"
	"errors"
	"testing"
)

const testPHCHash = "$argon2id$v=19$m=65536,t=3,p=2$c2FsdHNhbHRzYWx0c2FsdA$a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2U"

func TestPasswordAdmissionCoversEveryPrimitive(t *testing.T) {
	if err := passwordGate.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer passwordGate.Release()
	if _, err := HashPassword("password123"); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	if _, err := VerifyPassword("password123", testPHCHash); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	if err := DummyVerify("password123"); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
}

func TestPasswordAdmissionHonorsCanceledRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := HashPasswordContext(ctx, "password123"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := VerifyPasswordContext(ctx, "password123", testPHCHash); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := DummyVerifyContext(ctx, "password123"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
