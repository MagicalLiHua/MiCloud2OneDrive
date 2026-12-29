// Package statetest supplies a JSON round-tripping in-memory test provider.
package statetest

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/provider"
)

type Store struct {
	provider.StorageProvider
	mu                  sync.Mutex
	Docs                map[string][]byte
	Bytes               map[string][]byte
	Writes              int
	FailRead, FailWrite bool
}

func (s *Store) Quota(context.Context) (provider.QuotaInfo, *provider.Error) {
	return provider.QuotaInfo{Total: 1000, Used: 250, Remaining: 750, Backend: "onedrive"}, nil
}

func (s *Store) GetJSON(ctx context.Context, path string, out any) (bool, *provider.Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.FailRead {
		return false, &provider.Error{Status: 503, Code: "synthetic-marker"}
	}
	b, ok := s.Docs[path]
	if ok && json.Unmarshal(b, out) != nil {
		return false, &provider.Error{Status: 502}
	}
	return ok, nil
}

func (s *Store) PutJSONAtomic(ctx context.Context, path string, doc any) *provider.Error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.FailWrite {
		return &provider.Error{Status: 503, Stage: "synthetic-marker"}
	}
	b, e := json.Marshal(doc)
	if e != nil {
		return &provider.Error{Status: 502}
	}
	if s.Docs == nil {
		s.Docs = map[string][]byte{}
	}
	s.Docs[path] = b
	s.Writes++
	return nil
}

func (s *Store) PutBytes(ctx context.Context, path string, b []byte, sha1 string) *provider.Error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Bytes == nil {
		s.Bytes = map[string][]byte{}
	}
	if s.Bytes[path] == nil {
		s.Bytes[path] = b
	}
	return nil
}

func (s *Store) ReadPart(ctx context.Context, path string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Bytes[path], nil
}

type Handler interface {
	Handle(context.Context, string, string, state.M, string) (state.Response, bool)
}

func Call(t *testing.T, h Handler, method, path string, p state.M, want int) state.M {
	t.Helper()
	r, handled := h.Handle(t.Context(), method, path, p, "http://127.0.0.1")
	if !handled || r.StatusCode != want || r.Body["code"] != mapCode(want) {
		t.Fatalf("%s %s: handled=%v status=%d code=%v want=%d", method, path, handled, r.StatusCode, r.Body["code"], want)
	}
	return r.Body
}

func mapCode(code int) int {
	if code == 200 {
		return 0
	}
	return code
}
