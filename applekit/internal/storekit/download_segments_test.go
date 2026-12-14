package storekit

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hyperion-cs/appleseum/applekit/internal/applebackemu"
)

func rangeResponse(r *http.Request, data []byte) (*http.Response, error) {
	header := r.Header.Get("Range")
	if header == "" {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(len(data)), Request: r}, nil
	}
	first, last, ok := byteRangeHeader(header, int64(len(data)))
	if !ok {
		return &http.Response{StatusCode: http.StatusRequestedRangeNotSatisfiable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), ContentLength: 0, Request: r}, nil
	}
	response := &http.Response{StatusCode: http.StatusPartialContent, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data[first : last+1])), ContentLength: last - first + 1, Request: r}
	response.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, len(data)))
	return response, nil
}

func byteRangeHeader(header string, size int64) (int64, int64, bool) {
	if !strings.HasPrefix(header, "bytes=") || strings.Contains(header, ",") {
		return 0, 0, false
	}
	first, last, ok := strings.Cut(strings.TrimPrefix(header, "bytes="), "-")
	if !ok || first == "" || last == "" {
		return 0, 0, false
	}
	a, err := strconv.ParseInt(first, 10, 64)
	if err != nil || a < 0 || a >= size {
		return 0, 0, false
	}
	b, err := strconv.ParseInt(last, 10, 64)
	if err != nil || b < a {
		return 0, 0, false
	}
	return a, min(b, size-1), true
}

func TestSegmentedDownloadUsesEveryConnectionAndRestoresBytes(t *testing.T) {
	data := bytes.Repeat([]byte("parallel asset bytes\x00"), 300)
	expected := fmt.Sprintf("%x", md5.Sum(data))
	var (
		mu      sync.Mutex
		ranges  []string
		started = make(chan struct{}, 4)
		gate    = make(chan struct{})
	)
	s := &Session{Client: &http.Client{Transport: responseTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Range") == "bytes=0-0" {
			return rangeResponse(r, data)
		}
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()
		started <- struct{}{}
		select {
		case <-gate:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		return rangeResponse(r, data)
	})}}
	path := filepath.Join(t.TempDir(), "partial")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var progress []int64
	done := make(chan error, 1)
	go func() {
		done <- s.fetchToFileWithOptions(ctx, "https://download.itunes.apple.com/asset", path, expected, DownloadOptions{Segments: 4}, func(n, total int64) {
			mu.Lock()
			progress = append(progress, n)
			mu.Unlock()
			if total != int64(len(data)) {
				t.Error("segmented total changed", total)
			}
		})
	}()
	for range 4 {
		select {
		case <-started:
		case <-ctx.Done():
			close(gate)
			t.Fatal("segmented requests were serialized")
		}
	}
	close(gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ranges) != 4 {
		t.Fatal("unexpected connection count", ranges)
	}
	seen := map[string]bool{}
	for _, value := range ranges {
		if seen[value] {
			t.Fatal("duplicate range", value)
		}
		seen[value] = true
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatal("segmented file differs", err)
	}
	if len(progress) == 0 || progress[len(progress)-1] != int64(len(data)) {
		t.Fatal("progress did not finish at the asset size", progress)
	}
	for i := 1; i < len(progress); i++ {
		if progress[i] < progress[i-1] {
			t.Fatal("progress went backwards", progress)
		}
	}
}

func TestSegmentedDownloadFallsBackWithoutRangeSupport(t *testing.T) {
	data := bytes.Repeat([]byte("plain asset bytes"), 300)
	var gets []string
	s := &Session{Client: &http.Client{Transport: responseTransport(func(r *http.Request) (*http.Response, error) {
		gets = append(gets, r.Header.Get("Range"))
		// The CDN ignores Range and answers the whole asset.
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(len(data)), Request: r}, nil
	})}}
	path := filepath.Join(t.TempDir(), "partial")
	if err := s.fetchToFileWithOptions(context.Background(), "https://download.itunes.apple.com/asset", path, "", DownloadOptions{Segments: 4}, nil); err != nil {
		t.Fatal(err)
	}
	if len(gets) != 2 || gets[0] != "bytes=0-0" || gets[1] != "" {
		t.Fatal("range probe or fallback differed", gets)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, data) {
		t.Fatal("fallback file differs", err)
	}
}

func TestSegmentedDownloadRejectsMismatchAndRemovesPartial(t *testing.T) {
	data := bytes.Repeat([]byte("parallel asset bytes"), 300)
	for _, tc := range []struct {
		name   string
		md5    string
		adjust func(*http.Response)
		want   error
		text   string
	}{
		{name: "checksum", md5: strings.Repeat("0", 32), want: nil, text: "md5 mismatch"},
		{name: "bad range", md5: "", adjust: func(response *http.Response) {
			response.Header.Set("Content-Range", "bytes 0-0/1")
		}, text: "content range"},
		{name: "short range", md5: "", adjust: func(response *http.Response) {
			response.Body = io.NopCloser(bytes.NewReader(nil))
			response.ContentLength = 0
		}, text: "short"},
		{name: "server error", md5: "", adjust: func(response *http.Response) {
			response.StatusCode = http.StatusInternalServerError
		}, text: "HTTP 500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Session{Client: &http.Client{Transport: responseTransport(func(r *http.Request) (*http.Response, error) {
				response, err := rangeResponse(r, data)
				if err == nil && tc.adjust != nil && r.Header.Get("Range") != "bytes=0-0" {
					tc.adjust(response)
				}
				return response, err
			})}}
			path := filepath.Join(t.TempDir(), "partial")
			err := s.fetchToFileWithOptions(context.Background(), "https://download.itunes.apple.com/asset", path, tc.md5, DownloadOptions{Segments: 4}, nil)
			if err == nil || !strings.Contains(err.Error(), tc.text) {
				t.Fatal("expected segmented failure", tc.text, err)
			}
			if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatal("failed segmented download left the partial file", statErr)
			}
		})
	}
}

func TestSegmentedDownloadHonoursSizeAndIdleLimits(t *testing.T) {
	data := bytes.Repeat([]byte("parallel asset bytes"), 300)
	t.Run("size", func(t *testing.T) {
		s := &Session{Client: &http.Client{Transport: responseTransport(func(r *http.Request) (*http.Response, error) { return rangeResponse(r, data) })}}
		path := filepath.Join(t.TempDir(), "partial")
		err := s.fetchToFileWithOptions(context.Background(), "https://download.itunes.apple.com/asset", path, "", DownloadOptions{Segments: 4, MaxBytes: 100}, nil)
		if !errors.Is(err, ErrDownloadTooLarge) {
			t.Fatal("oversized asset was accepted", err)
		}
	})
	t.Run("idle", func(t *testing.T) {
		s := &Session{Client: &http.Client{Transport: responseTransport(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Range") == "bytes=0-0" {
				return rangeResponse(r, data)
			}
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}}
		path := filepath.Join(t.TempDir(), "partial")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := s.fetchToFileWithOptions(ctx, "https://download.itunes.apple.com/asset", path, "", DownloadOptions{Segments: 4, IdleTimeout: 20 * time.Millisecond}, nil)
		if err == nil || ctx.Err() != nil {
			t.Fatal("idle segmented transfer did not end first", err)
		}
		if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatal("idle segmented transfer kept the partial file", statErr)
		}
	})
}

func TestSegmentedDownloadOverVerifiedHttps(t *testing.T) {
	data := bytes.Repeat([]byte("https segmented asset\x00"), 4_096)
	steps, err := applebackemu.RangeAsset(fixtureAssetUrl, data, 5)
	if err != nil {
		t.Fatal(err)
	}
	s, backend := downloadBackend(t, applebackemu.HTTPS, downloadAccount(), fixtureDispatchUrl, steps...)
	defer backend.Close()
	path := filepath.Join(t.TempDir(), "partial")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err = s.fetchToFileWithOptions(ctx, fixtureAssetUrl, path, fmt.Sprintf("%x", md5.Sum(data)), DownloadOptions{Segments: 4}, nil); err != nil {
		t.Fatal(err)
	}
	if err = backend.Verify(); err != nil {
		t.Fatal(err)
	}
	if got, readErr := os.ReadFile(path); readErr != nil || !bytes.Equal(got, data) {
		t.Fatal("https segmented file differs", readErr)
	}
	ranges := 0
	for _, request := range backend.Requests() {
		if request.Header.Get("Range") != "" {
			ranges++
		}
	}
	if ranges != 5 {
		t.Fatal("https segmented transfer did not use the expected ranges", ranges)
	}
}
