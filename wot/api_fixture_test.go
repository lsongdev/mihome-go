package wot

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/lsongdev/mihome-go/api"
	"github.com/lsongdev/mihome-go/mihome"
)

type eventsFake struct {
	api.Service
	ready bool
}

func (f *eventsFake) HomeList() ([]mihome.Home, error) {
	return []mihome.Home{{ID: "1", Name: "mine"}, {ID: "2", Name: "shared", Shared: true}}, nil
}
func (f *eventsFake) OAuthReady() bool { return f.ready }

type fakeStream struct {
	events   chan mihome.Event
	followed chan struct{}
	once     sync.Once
}

func newFakeStream() *fakeStream {
	return &fakeStream{events: make(chan mihome.Event, 8), followed: make(chan struct{})}
}
func (f *fakeStream) Events() <-chan mihome.Event { return f.events }
func (f *fakeStream) Connected() bool             { return true }
func (f *fakeStream) Close() error                { return nil }
func (f *fakeStream) SetDevices(context.Context, []string) error {
	f.once.Do(func() { close(f.followed) })
	return nil
}

type apiFixture struct {
	*api.Server
	subscribed chan struct{}
	followed   <-chan struct{}
	once       sync.Once
}

func startAPIFixture(t *testing.T, service api.Service, stream *fakeStream) *apiFixture {
	t.Helper()
	server := api.New(service, api.Options{OpenEvents: func(context.Context, mihome.EventOptions) (api.EventStream, error) {
		return stream, nil
	}})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); server.RunEvents(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return &apiFixture{Server: server, subscribed: make(chan struct{}), followed: stream.followed}
}

func (s *apiFixture) SubscribeLiveEvents() (<-chan api.Event, func()) {
	events, unsubscribe := s.Server.SubscribeLiveEvents()
	s.once.Do(func() { close(s.subscribed) })
	return events, unsubscribe
}

func (s *apiFixture) awaitSubscription(t *testing.T, ctx context.Context) {
	t.Helper()
	for _, ready := range []<-chan struct{}{s.followed, s.subscribed} {
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal("native event fixture did not become ready")
		}
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
