package internal

import (
	"context"
	"testing"
)

func TestUserLocaleRoundTrip(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()
	locale, err := store.UserLocale(ctx, fx.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if locale != "" {
		t.Fatalf("new user locale = %q", locale)
	}
	if err := store.SetUserLocale(ctx, fx.user.ID, "zh"); err != nil {
		t.Fatal(err)
	}
	locale, err = store.UserLocale(ctx, fx.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if locale != "zh" {
		t.Fatalf("saved locale = %q", locale)
	}
	if err := store.SetUserLocale(ctx, "missing-user", "en"); err != ErrNotFound {
		t.Fatalf("missing user error = %v", err)
	}
}
