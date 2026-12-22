package keyd

// Benchmarks for what keyd costs in the request path. They run keyd in
// process, over plain HTTP on loopback, against the fake upstream from
// helpers_test.go. That upstream answers at once, so the figures are keyd's
// own cost in absolute time and not a share of a real completion. edge and
// TLS are not in the path, and the request log goes to io.Discard.
//
// BenchmarkChatLatency sends one request at a time, three ways:
//
//	direct        the client calls the fake upstream itself
//	keyd-free     through keyd, a model priced at zero: nothing is charged,
//	              so the key file is not written
//	keyd-charged  through keyd, a priced model: the request is charged
//
// ns/op is the whole exchange, to the end of the response. first-line-ns/op
// and last-line-ns/op are the time until the first and the last non-empty
// line of the body has been read (for a stream, the first chunk and
// "data: [DONE]"; a non-streaming body is one line).
//
// BenchmarkChargedRequestCeiling measures the most charged requests keyd
// completes per second. Every request that is charged more than zero ends in
// reservation.settle (meter.go), which calls Store.persist (store.go).
// persist holds persistMu, marshals every live key to JSON, writes that to a
// temp file, syncs the file, renames it over keys.json and syncs the
// directory. There is one such write per charged request and the writes do
// not overlap, so charged requests per second cannot pass one over the time
// of a write, however many clients are waiting. The write covers every live
// key, not only the one charged, so it is measured with 10 and with 1,000
// live keys. Many clients at once (8 x GOMAXPROCS) send charged non-streaming
// requests spread over all the keys.
//
// Results from one laptop on 2026-12-21: MacBook Pro (MacBookPro18,2), Apple
// M1 Max, 10 cores, 32 GB, macOS 27.0, internal SSD (APFS), on mains power,
// with other work running on the machine. Go 1.26.4 darwin/arm64. The
// command, from the repository root (TMPDIR only keeps the temp path short):
//
//	TMPDIR=/tmp/lg go test ./internal/keyd -run '^$' -bench . -benchtime 3s -count 5
//
// Each figure is the median of the five runs, in milliseconds, with the
// lowest and highest run in brackets.
//
//	non-streaming, whole exchange
//	  direct         0.053  (0.053 to 0.054)
//	  keyd-free      0.121  (0.119 to 0.130)
//	  keyd-charged  14.1    (11.2 to 15.3)
//	streaming       first chunk    "data: [DONE]"   whole exchange
//	  direct         0.058          0.067            0.071  (0.068 to 0.073)
//	  keyd-free      0.128          0.153            0.168  (0.164 to 0.170)
//	  keyd-charged   0.32 to 1.21   0.37 to 1.29    13.8    (13.5 to 14.1)
//
// The first chunk and "data: [DONE]" of keyd-charged are not stable from run
// to run, so they are given as the lowest and highest of ten runs and not as
// a median (see the last point below).
//
//	charged requests per second, 80 clients
//	  10 live keys     (keys.json 2.8 KB)   75  (74 to 76)
//	  1,000 live keys  (keys.json 278 KB)   68  (51 to 68)
//
// What the numbers say:
//
//   - keyd's own work (check the key, parse and rewrite the body, reserve,
//     forward, relay, format a log line) added about 0.07 ms to a
//     non-streaming request and to the first chunk of a stream, and about
//     0.1 ms to a whole stream.
//   - A charged request also waits for one key file write, 11 to 15 ms here.
//     A non-streaming response reached the client only after that write:
//     handleChat settles in a defer, and net/http sends a short response
//     when the handler returns. A stream had delivered every line, with
//     "data: [DONE]", before the write; only the end of the HTTP response
//     waited for it.
//   - On this disk keyd completed about 75 charged requests per second with
//     10 live keys and about 68 with 1,000. The write took about 13 ms with a
//     3 KB file and about 15 ms with a 278 KB file, so most of it is the fixed
//     cost of the two syncs and the rename, not the size of the file.
//   - A request that is charged nothing does not write the file (keyd-free).
//   - The first chunk of a charged stream is not a stable figure. It was
//     0.32 to 0.33 ms in the five runs of the table and 0.37 to 1.21 ms in
//     five more runs of the stream=true cases alone (-bench
//     'ChatLatency/stream=true') about fifteen minutes later. Over the same
//     ten runs direct was 0.055 to 0.065 ms and keyd-free 0.124 to 0.164 ms.
//     keyd runs the same code before the first chunk whether or not the
//     request is charged: the key file is written in settle, after the
//     stream has ended. Charged requests start 10 to 14 ms apart and the
//     others start back to back, so that pause is the likely cause, but no
//     benchmark in this file isolates it.
//
// A laptop number is a rough guide. On macOS os.File.Sync asks the drive to
// flush its cache (F_FULLFSYNC, in Go's internal/poll/fd_fsync_darwin.go);
// a Linux server and its disk will give a different write time, which was not
// measured. Run the command on the machine and the disk that will hold
// state_dir before quoting a ceiling.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

const benchFreeModel = "free-model"

// benchRig is keyd over a fake upstream, like harness, for a *testing.B.
type benchRig struct {
	upstreamURL string // the fake upstream's chat route
	keydURL     string // keyd's chat route
	keyFile     string
	keys        []string // plaintext keys, all live
	client      *http.Client
}

func newBenchRig(b *testing.B, liveKeys int) *benchRig {
	b.Helper()
	up := &fakeUpstream{b: upstreamBehavior{content: "hello", promptTokens: 10, completionTokens: 5}}
	up.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.serve(w, r)
		up.mu.Lock()
		up.requests = up.requests[:0] // serve records each request; keep that from growing
		up.mu.Unlock()
	}))
	b.Cleanup(up.srv.Close)

	cfg := testConfig(up.URL(), b.TempDir())
	cfg.Prices[benchFreeModel] = Price{}
	if err := cfg.Validate(); err != nil {
		b.Fatal(err)
	}
	logger := NewLogger(io.Discard)
	store, err := OpenStore(cfg.StateDir, logger)
	if err != nil {
		b.Fatal(err)
	}
	rig := &benchRig{
		upstreamURL: up.URL() + "/chat/completions",
		keyFile:     filepath.Join(cfg.StateDir, stateFileName),
		client:      &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 256}},
	}
	b.Cleanup(rig.client.CloseIdleConnections)
	// Keys go straight into the map and are written once: Store.insert would
	// sync the file once per key.
	exp, _ := parseExpiry(testExpiry)
	store.mu.Lock()
	for range liveKeys {
		plain, hash, err := newKey()
		if err != nil {
			b.Fatal(err)
		}
		store.keys[hash] = &Key{Hash: hash, Name: "bench", Limit: 1e6, LimitNano: limitNano(1e6), ExpiresAtRaw: testExpiry, ExpiresAt: exp, IncludeBYOK: true, CreatedAt: time.Now().UTC()}
		rig.keys = append(rig.keys, plain)
	}
	store.mu.Unlock()
	if err := store.persist(); err != nil {
		b.Fatal(err)
	}
	ts := httptest.NewServer(NewServer(cfg, store, logger).Handler())
	b.Cleanup(ts.Close)
	rig.keydURL = ts.URL + "/v1/chat/completions"
	return rig
}

// benchBody is sent unchanged on every path. It already carries what keyd
// would set, so the fake upstream does the same work when called directly.
func benchBody(b *testing.B, model string, stream bool) []byte {
	b.Helper()
	body := chatBody(model, "hi", stream)
	body["max_tokens"] = 100
	if stream {
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	data, err := json.Marshal(body)
	if err != nil {
		b.Fatal(err)
	}
	return data
}

// exchange posts body and reads the response to its end. It returns the time
// until the first and the last non-empty body line had been read.
func (r *benchRig) exchange(url, bearer string, body []byte) (first, last time.Duration, err error) {
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	start := time.Now()
	resp, err := r.client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, 0, fmt.Errorf("status %d", resp.StatusCode)
	}
	br := bufio.NewReader(resp.Body)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			last = time.Since(start)
			if first == 0 {
				first = last
			}
		}
		if err == io.EOF {
			return first, last, nil
		}
		if err != nil {
			return 0, 0, err
		}
	}
}

func BenchmarkChatLatency(b *testing.B) {
	for _, stream := range []bool{false, true} {
		for _, path := range []string{"direct", "keyd-free", "keyd-charged"} {
			b.Run(fmt.Sprintf("stream=%v/%s", stream, path), func(b *testing.B) {
				rig := newBenchRig(b, 10)
				url, bearer, model := rig.keydURL, rig.keys[0], testModel
				switch path {
				case "direct":
					url, bearer = rig.upstreamURL, ""
				case "keyd-free":
					model = benchFreeModel
				}
				body := benchBody(b, model, stream)
				var first, last time.Duration
				b.ResetTimer()
				for range b.N {
					f, l, err := rig.exchange(url, bearer, body)
					if err != nil {
						b.Fatal(err)
					}
					first += f
					last += l
				}
				b.ReportMetric(float64(first.Nanoseconds())/float64(b.N), "first-line-ns/op")
				b.ReportMetric(float64(last.Nanoseconds())/float64(b.N), "last-line-ns/op")
			})
		}
	}
}

func BenchmarkChargedRequestCeiling(b *testing.B) {
	for _, liveKeys := range []int{10, 1000} {
		b.Run(fmt.Sprintf("live-keys=%d", liveKeys), func(b *testing.B) {
			rig := newBenchRig(b, liveKeys)
			body := benchBody(b, testModel, false)
			var next atomic.Int64
			b.SetParallelism(8)
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					key := rig.keys[int(next.Add(1))%liveKeys]
					if _, _, err := rig.exchange(rig.keydURL, key, body); err != nil {
						b.Error(err)
						return
					}
				}
			})
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "req/s")
			if fi, err := os.Stat(rig.keyFile); err == nil {
				b.ReportMetric(float64(fi.Size()), "keyfile-bytes")
			}
		})
	}
}
