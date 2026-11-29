package store

import (
	"database/sql"
	"testing"
)

func TestMoneyEventsRunSerializableEverythingElseReadCommitted(t *testing.T) {
	for _, typ := range []string{"payment.completed", "payment.initiated", "wallet.lock", "wallet.capture", "wallet.release",
		"invoice.signed", "invoice.attempted", "sale.recorded", "sale.assigned", "discount.unlocked"} {
		if isolationFor(typ).Isolation != sql.LevelSerializable {
			t.Errorf("%s must be SERIALIZABLE", typ)
		}
	}
	for _, typ := range []string{"user.created", "listing.created", "swipe.right", "search.executed"} {
		if isolationFor(typ).Isolation != sql.LevelReadCommitted {
			t.Errorf("%s must be READ COMMITTED", typ)
		}
	}
}
