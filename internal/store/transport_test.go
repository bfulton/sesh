package store

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A transfer may take longer than its connection may stand still.
func TestStandstill(t *testing.T) {
	const limit, part = time.Second, 256 << 10
	defer func(d time.Duration) { standstill = d }(standstill)
	standstill = limit
	data := bytes.Repeat([]byte("x"), 128*part) // more than fits on the way
	for _, how := range []string{"http1", "tls", "http2"} {
		t.Run(how, func(t *testing.T) {
			tr := newTransport()
			t.Parallel()
			done := make(chan bool)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.ProtoMajor != map[bool]int{false: 1, true: 2}[how == "http2"] {
					t.Errorf("%s used", r.Proto)
				}
				next := func() { time.Sleep(limit / 40) }
				if strings.HasSuffix(r.URL.Path, "/still") {
					next = func() { <-done }
				}
				if strings.HasSuffix(r.URL.Path, "/late") {
					io.Copy(io.Discard, r.Body)
					time.Sleep(limit * 3 / 2)
				}
				if r.Method == http.MethodPut {
					for n := int64(1); n > 0; next() {
						n, _ = io.CopyN(io.Discard, r.Body, part)
					}
					w.WriteHeader(http.StatusNoContent)
					return
				}
				for i := 0; i < len(data); i += part {
					w.Write(data[i : i+part])
					next()
				}
			}))
			if srv.EnableHTTP2 = how == "http2"; how == "http1" {
				srv.Start()
			} else {
				srv.StartTLS()
				tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
			}
			defer srv.Close()
			defer close(done)
			r, _ := NewRemote(srv.URL)
			r.Client.Transport = tr
			ctx, cancel := context.WithTimeout(context.Background(), 30*limit)
			defer cancel()

			if err := r.Put(ctx, "v1/s/slow", data); err != nil {
				t.Errorf("a slow upload: %v", err)
			}
			// As behind a proxy that has taken it all in, and is still sending it.
			if err := r.Put(ctx, "v1/s/late", data); err != nil {
				t.Errorf("an upload that arrives later: %v", err)
			}
			time.Sleep(limit * 3 / 2) // between requests it can stand still
			if got, err := r.Get(ctx, "v1/s/slow"); err != nil || len(got) != len(data) {
				t.Errorf("a slow download: %d bytes, %v", len(got), err)
			}
			if err := r.Put(ctx, "v1/s/still", data); err == nil || !strings.Contains(err.Error(), "stood still") {
				t.Errorf("an upload that stands still: %v", err)
			}
			if _, err := r.Get(ctx, "v1/s/still"); err == nil || !strings.Contains(err.Error(), "stood still") {
				t.Errorf("a download that stands still: %v", err)
			}
		})
	}
}

// An upload to S3 gets another try.
func TestS3Standstill(t *testing.T) {
	defer func(d time.Duration) { standstill = d }(standstill)
	standstill = 500 * time.Millisecond
	done := make(chan bool)
	var tries atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tries.Add(1) == 1 {
			<-done
		}
		io.Copy(io.Discard, r.Body)
	}))
	defer srv.Close()
	defer close(done)
	s, err := NewS3("bucket", "", S3Config{AccessKeyID: "id", SecretAccessKey: "x", Endpoint: srv.URL, PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Put(ctx, "v1/s/a", bytes.Repeat([]byte("x"), 16<<20)); err != nil || tries.Load() < 2 {
		t.Errorf("after %d tries: %v", tries.Load(), err)
	}
}
