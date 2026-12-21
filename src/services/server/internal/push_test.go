package internal

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
)

func TestPushSubscriptionsStoreAndDelete(t *testing.T) {
	store := NewStore(testStorePool(t))
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "push-"+uuid.NewString()+"@example.com", "hash", "Push Test")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "https://push.example.test/sub/" + uuid.NewString()
	if err := store.UpsertPushSubscription(ctx, user.ID, endpoint, "p256dh", "auth"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertPushSubscription(ctx, user.ID, endpoint, "p256dh-2", "auth-2"); err != nil {
		t.Fatal(err)
	}
	subs, err := store.ListPushSubscriptions(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(subs) != 1 || subs[0].P256dh != "p256dh-2" || subs[0].Auth != "auth-2" {
		t.Fatalf("subscriptions = %+v", subs)
	}
	if err := store.DeletePushSubscription(ctx, user.ID, endpoint); err != nil {
		t.Fatal(err)
	}
	if subs, err := store.ListPushSubscriptions(ctx, user.ID); err != nil || len(subs) != 0 {
		t.Fatalf("subscriptions after delete = %+v, %v", subs, err)
	}
}

func TestPushServiceHasEphemeralKeysAndDedupe(t *testing.T) {
	service := newPushService(Config{}, nil, nil)
	if !service.enabledForClient() || service.publicVAPIDKey() == "" {
		t.Fatal("push service did not initialize")
	}
	if !service.shouldSend("key") {
		t.Fatal("first key should be sendable")
	}
	if service.shouldSend("key") {
		t.Fatal("duplicate key should be suppressed")
	}
}

func TestPushServiceDeliversToSubscribedEndpoint(t *testing.T) {
	t.Setenv(pushAllowedHostsEnv, "push.example.test")
	store := NewStore(testStorePool(t))
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "push-delivery-"+uuid.NewString()+"@example.com", "hash", "Push Delivery")
	if err != nil {
		t.Fatal(err)
	}
	privateKey, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	if _, err := rand.Read(auth); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int64
	var authorization string
	var bodyLength int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		authorization = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		bodyLength = len(body)
		w.WriteHeader(http.StatusCreated)
	}))
	defer target.Close()
	targetURL, err := url.Parse(target.URL)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "https://push.example.test/push"
	if err := store.UpsertPushSubscription(ctx, user.ID, endpoint, base64.RawURLEncoding.EncodeToString(privateKey.PublicKey().Bytes()), base64.RawURLEncoding.EncodeToString(auth)); err != nil {
		t.Fatal(err)
	}
	service := newPushService(Config{}, store, nil)
	service.client = &http.Client{Transport: rewriteTransport{target: targetURL}}
	service.notify(ctx, user.ID, "Agent 需要你的审批", "session", "notice:test", "/?session=test")
	if hits.Load() != 1 {
		t.Fatalf("push endpoint hits = %d, want 1", hits.Load())
	}
	if !strings.HasPrefix(strings.ToLower(authorization), "vapid ") || bodyLength == 0 {
		t.Fatalf("push request headers/body invalid: authorization=%q body=%d", authorization, bodyLength)
	}
}

type rewriteTransport struct {
	target *url.URL
}

func (r rewriteTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.URL.Scheme = r.target.Scheme
	clone.URL.Host = r.target.Host
	return http.DefaultTransport.RoundTrip(clone)
}

func TestPushServiceSkipsAndDeletesDisallowedStoredEndpoint(t *testing.T) {
	store := NewStore(testStorePool(t))
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "push-legacy-"+uuid.NewString()+"@example.com", "hash", "Push Legacy")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "http://127.0.0.1:1/internal"
	if err := store.UpsertPushSubscription(ctx, user.ID, endpoint, "p256dh", "auth"); err != nil {
		t.Fatal(err)
	}
	service := &pushService{store: store, enabled: true}
	service.notify(ctx, user.ID, "Agent 命令已结束", "body", "tag", "/")
	subscriptions, err := store.ListPushSubscriptions(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(subscriptions) != 0 {
		t.Fatalf("disallowed stored subscriptions = %+v, want deleted", subscriptions)
	}
}
