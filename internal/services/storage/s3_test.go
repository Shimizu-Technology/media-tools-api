package storage

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

type fakeTransport func(*http.Request) (*http.Response, error)

func (f fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// slowBody delivers one byte a minute and, like a real connection, stops when
// the request's context ends.
type slowBody struct {
	ctx       context.Context
	remaining int
}

func (b *slowBody) Read(p []byte) (int, error) {
	if b.remaining == 0 {
		return 0, io.EOF
	}
	select {
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-time.After(time.Minute):
		b.remaining--
		p[0] = 'a'
		return 1, nil
	}
}

func (b *slowBody) Close() error { return nil }

func testS3(sessionToken string) *S3 {
	return NewS3("synthetic", "synthetic", sessionToken, "test-region", "test-bucket", "", 15)
}

// slowS3 answers at once but takes the given number of minutes to send the object.
func slowS3(minutes int) *S3 {
	s := testS3("")
	s.client.Transport = fakeTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: &slowBody{ctx: r.Context(), remaining: minutes}}, nil
	})
	return s
}

// synctest gives the test a fake clock, so these minutes pass instantly.
func TestDownloadMayTakeLongerThanTwoMinutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "source")
		if err := slowS3(10).DownloadFile(context.Background(), "key", path); err != nil {
			t.Fatalf("a slow but steady download failed: %v", err)
		}
		if info, err := os.Stat(path); err != nil || info.Size() != 10 {
			t.Fatalf("downloaded file = %v, %v; want 10 bytes", info, err)
		}
	})
}

func TestDownloadStopsAtTheCallersDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		err := slowS3(10).DownloadFile(ctx, "key", filepath.Join(t.TempDir(), "source"))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("download error = %v, want the caller's deadline", err)
		}
	})
}

// Removing the overall client timeout must not leave any phase unlimited.
func TestTransportLimitsEachPhaseBeforeTheBody(t *testing.T) {
	s := testS3("")
	transport, ok := s.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport = %T, want *http.Transport", s.client.Transport)
	}
	if s.client.Timeout != 0 {
		t.Errorf("client timeout %s also limits the body", s.client.Timeout)
	}
	if transport.DialContext == nil || transport.TLSHandshakeTimeout <= 0 || transport.ResponseHeaderTimeout <= 0 {
		t.Errorf("unlimited phase: dial=%t tls=%s headers=%s", transport.DialContext != nil, transport.TLSHandshakeTimeout, transport.ResponseHeaderTimeout)
	}
	if http.DefaultTransport.(*http.Transport).ResponseHeaderTimeout != 0 {
		t.Error("the shared default transport was changed")
	}
}

func TestStalledDeleteStillEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := testS3("")
		s.client.Transport = fakeTransport(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		started := time.Now()
		if err := s.DeleteObject(context.Background(), "key"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("delete error = %v, want a timeout", err)
		}
		if waited := time.Since(started); waited > 5*time.Minute {
			t.Fatalf("a stalled delete held its caller for %s", waited)
		}
	})
}

func TestUploadLinksOutlivePlaybackLinks(t *testing.T) {
	expires := func(raw string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return parsed.Query().Get("X-Amz-Expires")
	}

	s := testS3("")
	if got := expires(s.PresignedPutURL("key", "audio/mp4")); got != "21600" {
		t.Errorf("upload link lasts %ss, want 21600s", got)
	}
	if got := expires(s.PresignedGetURL("key")); got != "900" {
		t.Errorf("playback link lasts %ss, want its own 900s setting", got)
	}
	// Account deletion waits this long, so it must match the links in circulation.
	if got := s.UploadURLExpiry(); got != 6*time.Hour {
		t.Errorf("UploadURLExpiry = %s, want 6h", got)
	}

	temporary := testS3("session-token")
	if got := expires(temporary.PresignedPutURL("key", "audio/mp4")); got != "3600" {
		t.Errorf("link signed with a session token lasts %ss, want 3600s", got)
	}
	if got := temporary.UploadURLExpiry(); got != time.Hour {
		t.Errorf("UploadURLExpiry with a session token = %s, want 1h", got)
	}
}

func TestHeadObjectReportsOnlyA404AsMissing(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError} {
		s := testS3("")
		s.client.Transport = fakeTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: make(http.Header), Body: http.NoBody}, nil
		})
		_, err := s.HeadObject(context.Background(), "key")
		if err == nil || errors.Is(err, ErrObjectNotFound) != (status == http.StatusNotFound) {
			t.Errorf("status %d: error = %v", status, err)
		}
	}
}
