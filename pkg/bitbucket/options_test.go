package bitbucket

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/bitbucket-cli/bb/pkg/auth"
)

func TestNewClientWithBaseURLAndCredential(t *testing.T) {
	var mu sync.Mutex
	var paths, auths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		fmt.Fprint(w, `{"values":[{"slug":"repo-a","name":"Repo A"}]}`)
	}))
	defer server.Close()

	// A trailing slash on the base must not double up in request paths.
	c, err := NewClientWith(WithBaseURL(server.URL+"/2.0/"), WithCredential(auth.Credential{Token: "dummy"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.httpClient.canRefresh {
		t.Error("a supplied credential must never be refreshed")
	}

	// Direct helper, Request, and the generated client all use the base.
	if _, err := c.ListRepositories(context.Background(), "ws"); err != nil {
		t.Fatal(err)
	}
	resp, err := c.Request(context.Background(), http.MethodGet, "/user", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	gen, err := c.GetUser(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	gen.Body.Close()

	want := []string{"/2.0/repositories/ws", "/2.0/user", "/2.0/user"}
	if fmt.Sprint(paths) != fmt.Sprint(want) {
		t.Errorf("paths = %v, want %v", paths, want)
	}
	for i, a := range auths {
		if a != "Bearer dummy" {
			t.Errorf("request %d sent Authorization %q, want the supplied dummy token", i, a)
		}
	}
}

func TestNewClientWithBaseURLKeepsCredentialOnItsOrigin(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("request reached a server outside the configured base: %s", r.URL)
	}))
	defer other.Close()
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	c, err := NewClientWith(WithBaseURL(server.URL), WithCredential(auth.Credential{Token: "dummy"}))
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := c.Request(context.Background(), http.MethodGet, other.URL+"/x", nil); err == nil {
		resp.Body.Close()
		t.Error("an absolute URL outside the base origin must be refused")
	}
}

func TestNewClientWithRejectsBadBaseURL(t *testing.T) {
	for _, raw := range []string{"", "api.bitbucket.org/2.0", "ftp://example.com", "https://user:pw@example.com/2.0", "://x"} {
		if _, err := NewClientWith(WithBaseURL(raw), WithCredential(auth.Credential{Token: "dummy"})); err == nil {
			t.Errorf("accepted base URL %q", raw)
		}
	}
}
