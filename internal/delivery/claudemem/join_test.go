package claudemem

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestAPairingWorksOnceWithItsSecretAndNotForLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var held pairings
		held.add("a", pairing{secret: "s", invite: "i", expires: time.Now().Add(pairingLives)})
		if _, ok := held.take("a", "wrong"); ok {
			t.Error("a wrong secret took the pairing")
		}
		if got, ok := held.take("a", "s"); !ok || got.invite != "i" {
			t.Errorf("take = %+v, %v", got, ok)
		}
		if _, ok := held.take("a", "s"); ok {
			t.Error("the pairing was taken twice")
		}
		held.add("b", pairing{secret: "s", expires: time.Now().Add(pairingLives)})
		time.Sleep(pairingLives + time.Second)
		if _, ok := held.take("b", "s"); ok {
			t.Error("an expired pairing was taken")
		}
		held.add("c", pairing{secret: "s", expires: time.Now().Add(pairingLives)})
		if len(held.byID) != 1 {
			t.Errorf("%d pairings are held, want 1: the expired one stays", len(held.byID))
		}
	})
}
