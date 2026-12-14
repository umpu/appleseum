package storekit

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hyperion-cs/appleseum/applekit/internal/httpx"
)

// rangeProbe asks for a single byte: an asset that answers 206 can be split,
// one that ignores Range falls back to the ordinary streaming request.
func (s *Session) rangeProbe(ctx context.Context, url string, options DownloadOptions) (total int64, err error) {
	req, err := http.NewRequestWithContext(httpx.WithSeparateConnection(httpx.WithProfile(ctx, httpx.Configurator)), http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", DefaultDownloadUserAgent)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Range", "bytes=0-0")
	client := &http.Client{Transport: s.Client.Transport, Jar: s.Client.Jar}
	res, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("download request: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusPartialContent {
		return 0, nil
	}
	var first, last, size int64
	header := res.Header.Get("Content-Range")
	if _, err = fmt.Sscanf(header, "bytes %d-%d/%d", &first, &last, &size); err != nil || first != 0 || last != 0 || size <= 0 {
		return 0, nil
	}
	if options.MaxBytes > 0 && size > options.MaxBytes {
		return 0, ErrDownloadTooLarge
	}
	return size, nil
}

// segmentProgress sums the bytes of all connections and repeats at most every
// progressInterval, matching the reporting of a single stream.
type segmentProgress struct {
	total  int64
	done   atomic.Int64
	report func(int64, int64)

	mu   sync.Mutex
	last time.Time
}

func (p *segmentProgress) add(n int) {
	received := p.done.Add(int64(n))
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.report == nil || time.Since(p.last) < progressInterval {
		return
	}
	p.last = time.Now()
	p.report(received, p.total)
}

func (p *segmentProgress) finish() {
	if p.report != nil {
		p.report(p.done.Load(), p.total)
	}
}

// segmentWriter bounds one connection by the asset limits and the idle timer.
type segmentWriter struct {
	file     *os.File
	offset   int64
	limit    int64
	written  int64
	options  DownloadOptions
	idle     *time.Timer
	checked  time.Time
	progress *segmentProgress
}

func (w *segmentWriter) write(p []byte) error {
	if int64(len(p)) > w.limit-w.written {
		return ErrDownloadTooLarge
	}
	if w.options.CheckSpace != nil && time.Since(w.checked) >= time.Second {
		if err := w.options.CheckSpace(); err != nil {
			return err
		}
		w.checked = time.Now()
	}
	n, err := w.file.WriteAt(p, w.offset+w.written)
	w.written += int64(n)
	if n > 0 {
		w.progress.add(n)
		if w.idle != nil {
			w.idle.Reset(w.options.IdleTimeout)
		}
	}
	return err
}

// segment copies one byte range into the file, failing on a short response.
func (s *Session) segment(ctx context.Context, url string, start, end int64, w *segmentWriter) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if w.options.IdleTimeout > 0 {
		w.idle = time.AfterFunc(w.options.IdleTimeout, cancel)
		defer w.idle.Stop()
	}
	req, err := http.NewRequestWithContext(httpx.WithSeparateConnection(httpx.WithProfile(ctx, httpx.Configurator)), http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", DefaultDownloadUserAgent)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	client := &http.Client{Transport: s.Client.Transport, Jar: s.Client.Jar}
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download request: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("download HTTP %d", res.StatusCode)
	}
	var first, last, size int64
	header := res.Header.Get("Content-Range")
	if _, err = fmt.Sscanf(header, "bytes %d-%d/%d", &first, &last, &size); err != nil || first != start || last != end {
		return fmt.Errorf("unexpected IPA content range %q", header)
	}
	w.limit = end - start + 1
	buffer := make([]byte, 65_536)
	for {
		n, readErr := res.Body.Read(buffer)
		if n > 0 {
			if err = w.write(buffer[:n]); err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("write download: %w", readErr)
		}
		if err = ctx.Err(); err != nil {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if w.written != w.limit {
		return fmt.Errorf("download range %d-%d is short: %d of %d bytes", start, end, w.written, w.limit)
	}
	return nil
}

// fileChecksum is the MD5 of the assembled asset, read back from disk because
// parallel ranges cannot share one streaming hash.
func fileChecksum(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	checksum := md5.New()
	if _, err = io.Copy(checksum, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(checksum.Sum(nil)), nil
}

// fetchRanges downloads the asset over Segments connections. handled is false
// when the CDN does not serve ranges, so the caller streams it in one request.
func (s *Session) fetchRanges(ctx context.Context, url, path, expectedMd5 string, options DownloadOptions, progress func(int64, int64)) (handled bool, err error) {
	total, err := s.rangeProbe(ctx, url, options)
	if err != nil || total == 0 {
		return false, err
	}
	// Every asset is split, however small: on a slow link even a few
	// megabytes gain from parallel ranges, and a tiny file costs nothing.
	segments := min(options.Segments, int(total))
	if segments < 2 {
		return false, nil
	}
	if options.BeforeWrite != nil {
		if err = options.BeforeWrite(total); err != nil {
			return true, err
		}
	}
	file, err := os.Create(path)
	if err != nil {
		return true, err
	}
	defer func() {
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			err = removeDownloadFile(path, err)
		}
	}()
	if err = file.Truncate(total); err != nil {
		return true, err
	}
	state := &segmentProgress{total: total, report: progress, last: time.Now()}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Ceil, so the ranges cover the asset exactly; the last one may be short.
	step := (total + int64(segments) - 1) / int64(segments)
	var (
		group sync.WaitGroup
		once  sync.Once
		fail  error
	)
	for start := int64(0); start < total; start += step {
		end := min(start+step, total) - 1
		writer := &segmentWriter{file: file, offset: start, limit: end - start + 1, options: options, progress: state, checked: time.Now()}
		group.Go(func() {
			if segmentErr := s.segment(ctx, url, start, end, writer); segmentErr != nil {
				once.Do(func() { fail = segmentErr })
				cancel()
			}
		})
	}
	group.Wait()
	if fail != nil {
		return true, fail
	}
	if err = ctx.Err(); err != nil {
		return true, err
	}
	if expectedMd5 != "" {
		var got string
		if got, err = fileChecksum(path); err != nil {
			return true, err
		}
		if !strings.EqualFold(got, expectedMd5) {
			return true, fmt.Errorf("download md5 mismatch: expected %s got %s", expectedMd5, got)
		}
	}
	state.finish()
	return true, nil
}
