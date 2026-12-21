package internal

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func createRefreshFixture(t *testing.T, store *Store) (User, Device, string) {
	t.Helper()
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "refresh-"+newID()+"@example.com", "hash", "Refresh")
	if err != nil {
		t.Fatal(err)
	}
	device, err := store.UpsertViewerDevice(ctx, user.ID, "", "Web", "web")
	if err != nil {
		t.Fatal(err)
	}
	token, err := store.CreateRefreshToken(ctx, user.ID, device.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return user, device, token
}

func refreshTokenExists(t *testing.T, store *Store, rawToken string) bool {
	t.Helper()
	var exists bool
	if err := store.Pool().QueryRow(context.Background(), `SELECT EXISTS(SELECT 1 FROM auth_refresh_tokens WHERE token_hash=$1)`, HashToken(rawToken)).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

func activeFamilyTokens(t *testing.T, store *Store, familyID string) int {
	t.Helper()
	var count int
	if err := store.Pool().QueryRow(context.Background(), `SELECT count(*) FROM auth_refresh_tokens WHERE family_id=$1 AND revoked_at IS NULL AND expires_at>now()`, familyID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestConcurrentRefreshWithinGraceBothSucceed(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	_, _, token := createRefreshFixture(t, store)
	ctx := context.Background()

	type result struct {
		rotation RefreshRotation
		err      error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rotation, err := store.RotateRefreshToken(ctx, token, time.Hour, time.Minute)
			results <- result{rotation: rotation, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	var rotations []RefreshRotation
	for result := range results {
		if result.err != nil {
			t.Fatalf("concurrent refresh failed: %v", result.err)
		}
		rotations = append(rotations, result.rotation)
	}
	if len(rotations) != 2 {
		t.Fatalf("rotations = %d", len(rotations))
	}
	if rotations[0].Token == rotations[1].Token {
		t.Fatal("concurrent refreshes returned the same token")
	}
	if rotations[0].FamilyID == "" || rotations[0].FamilyID != rotations[1].FamilyID {
		t.Fatalf("family ids = %q / %q", rotations[0].FamilyID, rotations[1].FamilyID)
	}
	if got := activeFamilyTokens(t, store, rotations[0].FamilyID); got != 2 {
		t.Fatalf("active family tokens = %d, want 2", got)
	}
	for _, rotation := range rotations {
		if _, err := store.RotateRefreshToken(ctx, rotation.Token, time.Hour, time.Minute); err != nil {
			t.Fatalf("in-grace issued token did not work: %v", err)
		}
	}
}

func TestRefreshReuseOutsideGraceRevokesFamily(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	_, _, token := createRefreshFixture(t, store)
	ctx := context.Background()

	rotation, err := store.RotateRefreshToken(ctx, token, time.Hour, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE auth_refresh_tokens SET revoked_at=now()-interval '5 minutes' WHERE token_hash=$1`, HashToken(token)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RotateRefreshToken(ctx, token, time.Hour, 30*time.Second); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("outside-grace replay error = %v, want ErrUnauthorized", err)
	}
	if got := activeFamilyTokens(t, store, rotation.FamilyID); got != 0 {
		t.Fatalf("outside-grace replay left %d active family tokens", got)
	}
	if _, err := store.RotateRefreshToken(ctx, rotation.Token, time.Hour, 30*time.Second); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("family token survived replay: %v", err)
	}
}

func TestRefreshReuseWithZeroGraceRevokesFamily(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	_, _, token := createRefreshFixture(t, store)
	ctx := context.Background()

	rotation, err := store.RotateRefreshToken(ctx, token, time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RotateRefreshToken(ctx, token, time.Hour, 0); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("zero-grace replay error = %v, want ErrUnauthorized", err)
	}
	if got := activeFamilyTokens(t, store, rotation.FamilyID); got != 0 {
		t.Fatalf("zero-grace replay left %d active family tokens", got)
	}
}

func TestCleanupExpiredRefreshTokens(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "cleanup-"+newID()+"@example.com", "hash", "Cleanup")
	if err != nil {
		t.Fatal(err)
	}
	userDevice, err := store.UpsertViewerDevice(ctx, user.ID, "", "Web", "web")
	if err != nil {
		t.Fatal(err)
	}

	active, err := store.CreateRefreshToken(ctx, user.ID, userDevice.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	oldExpired, err := store.CreateRefreshToken(ctx, user.ID, userDevice.ID, -31*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	rotatedOld, err := store.CreateRefreshToken(ctx, user.ID, userDevice.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	rotatedNew, err := store.RotateRefreshToken(ctx, rotatedOld, time.Hour, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	recentRevokedExpired, err := store.CreateRefreshToken(ctx, user.ID, userDevice.ID, -time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE auth_refresh_tokens SET revoked_at=now() WHERE token_hash=$1`, HashToken(recentRevokedExpired)); err != nil {
		t.Fatal(err)
	}

	deleted, err := store.CleanupExpiredRefreshTokens(ctx, 30*24*time.Hour, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf("deleted = %d, want 1", deleted)
	}
	for label, token := range map[string]string{
		"active": active, "rotated old": rotatedOld, "rotated new": rotatedNew.Token, "recent revoked expired": recentRevokedExpired,
	} {
		if !refreshTokenExists(t, store, token) {
			t.Fatalf("%s refresh row was deleted", label)
		}
	}
	if refreshTokenExists(t, store, oldExpired) {
		t.Fatal("old expired refresh row was not deleted")
	}

	// An expired row revoked inside the grace window must survive even with a
	// zero retention: in-grace rows are needed for concurrent refresh.
	deleted, err = store.CleanupExpiredRefreshTokens(ctx, 0, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 0 {
		t.Fatalf("in-grace cleanup deleted = %d, want 0", deleted)
	}
	if !refreshTokenExists(t, store, recentRevokedExpired) {
		t.Fatal("in-grace expired refresh row was deleted")
	}
	if _, err := pool.Exec(ctx, `UPDATE auth_refresh_tokens SET revoked_at=now()-interval '2 minutes' WHERE token_hash=$1`, HashToken(recentRevokedExpired)); err != nil {
		t.Fatal(err)
	}
	deleted, err = store.CleanupExpiredRefreshTokens(ctx, 0, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf("outside-grace cleanup deleted = %d, want 1", deleted)
	}
}

func TestHTTPConcurrentRefreshWithinGrace(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := NewServer(Config{
		Secret: strings.Repeat("s", 32), PublicURL: "http://127.0.0.1",
		AccessTTL: time.Minute, RefreshTTL: time.Hour, RefreshGrace: time.Minute,
		AssetDir: t.TempDir(),
	}, store, nil, logger)
	t.Cleanup(func() { _ = server.Close() })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 20 * time.Second}
	registerTestUser(t, client, httpServer.URL)
	oldToken := cookieByNameFromJar(t, client, httpServer.URL, "ws_refresh")
	if oldToken == "" {
		t.Fatal("register did not set ws_refresh")
	}

	responses := make(chan *http.Response, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			request, err := http.NewRequest(http.MethodPost, httpServer.URL+"/api/v1/auth/refresh", nil)
			if err != nil {
				responses <- nil
				return
			}
			request.AddCookie(&http.Cookie{Name: "ws_refresh", Value: oldToken})
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				response = nil
			}
			responses <- response
		}()
	}
	close(start)
	wg.Wait()
	close(responses)

	refreshCookies := map[string]struct{}{}
	for response := range responses {
		if response == nil {
			t.Fatal("concurrent refresh request failed")
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(response.Body)
			t.Fatalf("concurrent refresh status = %d, body = %s", response.StatusCode, body)
		}
		cookie := responseCookie(response, "ws_refresh")
		if cookie == nil || cookie.Value == "" {
			t.Fatal("concurrent refresh did not return a refresh cookie")
		}
		refreshCookies[cookie.Value] = struct{}{}
	}
	if len(refreshCookies) != 2 {
		t.Fatalf("distinct refresh cookies = %d, want 2", len(refreshCookies))
	}
}
