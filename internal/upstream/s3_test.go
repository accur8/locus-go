package upstream

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// fakeS3 answers PutObject the way S3 does for If-None-Match: *: 412
// PreconditionFailed when the key holds an object, and 409
// ConditionalRequestConflict for keys listed in conflict.
type fakeS3 struct {
	mu       sync.Mutex
	objects  map[string][]byte
	conflict map[string]bool
	sawCond  []string
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		http.Error(w, "unexpected "+r.Method, http.StatusMethodNotAllowed)
		return
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sawCond = append(f.sawCond, r.Header.Get("If-None-Match"))
	errXML := func(status int, code string) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>`+code+`</Code><Message>x</Message></Error>`)
	}
	if f.conflict[r.URL.Path] {
		errXML(http.StatusConflict, "ConditionalRequestConflict")
		return
	}
	if _, ok := f.objects[r.URL.Path]; ok && r.Header.Get("If-None-Match") == "*" {
		errXML(http.StatusPreconditionFailed, "PreconditionFailed")
		return
	}
	f.objects[r.URL.Path] = body
	w.WriteHeader(http.StatusOK)
}

func TestPutObjectIsWriteOnceAtS3(t *testing.T) {
	fake := &fakeS3{objects: map[string][]byte{}, conflict: map[string]bool{"/bucket/racing.jar": true}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	c := newS3ClientAt(srv.URL)

	src := filepath.Join(t.TempDir(), "a.jar")
	if err := os.WriteFile(src, []byte("first"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if err := c.PutObject(ctx, "bucket", "a.jar", src, ""); err != nil {
		t.Fatalf("first put: %v", err)
	}
	if err := os.WriteFile(src, []byte("second"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.PutObject(ctx, "bucket", "a.jar", src, ""); !errors.Is(err, ErrObjectExists) {
		t.Fatalf("second put of the same key: got %v, want ErrObjectExists", err)
	}
	if got := string(fake.objects["/bucket/a.jar"]); got != "first" {
		t.Fatalf("object holds %q, want the first put's bytes", got)
	}
	if err := c.PutObject(ctx, "bucket", "racing.jar", src, ""); !errors.Is(err, ErrObjectExists) {
		t.Fatalf("put racing another conditional put: got %v, want ErrObjectExists", err)
	}
	for i, h := range fake.sawCond {
		if h != "*" {
			t.Fatalf("put %d sent If-None-Match %q, want *", i, h)
		}
	}
}
