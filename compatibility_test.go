// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daeuniverse/dae/component/mitm"
	mitmca "github.com/daeuniverse/dae/component/mitm/ca"
	"github.com/daeuniverse/dae/component/mitm/surge"
	"github.com/daeuniverse/dae/component/plugin"
)

func TestRoutingPrerequisitesMatchSurgeModule(t *testing.T) {
	// The upstream module intentionally rejects alternate API hosts instead
	// of including them in MITM. Keep the native plugin's prerequisite policy
	// aligned with the independently parsed sgmodule, without other ad rules.
	module, err := surge.Parse(`[Rule]
DOMAIN,api.biliapi.com,REJECT,pre-matching,extended-matching
DOMAIN,app.biliapi.com,REJECT,pre-matching,extended-matching
DOMAIN,api.biliapi.net,REJECT,pre-matching,extended-matching
DOMAIN,app.biliapi.net,REJECT,pre-matching,extended-matching
[MITM]
hostname = grpc.biliapi.net, app.bilibili.com, api.bilibili.com, www.bilibili.com
`, nil)
	if err != nil {
		t.Fatal(err)
	}
	engine, err := surge.NewEngine(surge.EngineOptions{BodyMemory: testBodyMemory, Modules: []*surge.Module{module}, MaxBodySize: maxBody, MaxConcurrentScripts: 1, ScriptTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	got, want := newTestPlugin(t, testConfig(t)).Plan(), engine.Plan()
	// The host annotates Surge rules with source locations for diagnostics;
	// these do not affect routing or capture semantics.
	for _, rule := range want.EarlyRoutes {
		rule.Sources = nil
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("native routing/capture plan differs from Surge prerequisites: got=%+v want=%+v", got, want)
	}
}

func TestCompressedGRPCThroughPublicHost(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca.key")
	if err := mitmca.Generate(certFile, keyFile, "bilijump compatibility", time.Hour); err != nil {
		t.Fatal(err)
	}
	authority, err := mitmca.Load(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := os.ReadFile(certFile)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cert) {
		t.Fatal("load test CA")
	}
	for _, hostname := range []string{"grpc.biliapi.net", "app.bilibili.com"} {
		for _, h2 := range []bool{false, true} {
			for _, encodingHeader := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/h2=%v/encoding_header=%v", hostname, h2, encodingHeader), func(t *testing.T) {
					conf := testConfig(t)
					conf.WaitTimeout = time.Second
					p := newTestPlugin(t, conf)
					startWorker(t, p, fixtureClient(t, func(*http.Request) (*http.Response, error) {
						return modelResponse(`{"ads":[{"start_time":10,"end_time":20}]}`), nil
					}, nil))
					host, err := mitm.New(mitm.Options{Authority: authority, UpstreamTLSConfig: &tls.Config{RootCAs: roots}}, mitm.Instance{ID: "native", Type: "bilijump", Plugin: p})
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = host.Close() })
					request := dmRequest(context.Background(), 200, 1)
					request.URL.Host = hostname
					request.Host = hostname
					if !encodingHeader {
						request.Header.Del("Grpc-Encoding")
					}
					original, _ := io.ReadAll(request.Body)
					_ = request.Body.Close()
					request.Body = io.NopCloser(bytes.NewReader(original))
					var upstreamConnections sync.WaitGroup
					var certificateProbes atomic.Int32
					t.Cleanup(upstreamConnections.Wait)
					upstream := func(context.Context, string, string) (net.Conn, error) {
						client, server := net.Pipe()
						upstreamConnections.Go(func() {
							defer server.Close()
							cfg := authority.TLSConfig(hostname)
							cfg.NextProtos = []string{"http/1.1"}
							conn := tls.Server(server, cfg)
							_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
							r, err := http.ReadRequest(bufio.NewReader(conn))
							if errors.Is(err, io.EOF) && conn.ConnectionState().HandshakeComplete {
								// Certificate selection must never dial the upstream.
								certificateProbes.Add(1)
								return
							}
							if err != nil {
								t.Error(err)
								return
							}
							body, err := io.ReadAll(r.Body)
							_ = r.Body.Close()
							if err != nil || !bytes.Equal(body, original) {
								t.Error("intercepted request was not preserved")
							}
							response := dmResponse()
							response.ProtoMajor, response.ProtoMinor = 1, 1
							response.ContentLength = -1
							response.TransferEncoding = []string{"chunked"}
							if !encodingHeader {
								response.Header.Del("Grpc-Encoding")
							}
							response.Close = true
							if err := response.Write(conn); err != nil {
								t.Error(err)
							}
							_ = response.Body.Close()
						})
						return client, nil
					}
					transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, ForceAttemptHTTP2: h2,
						DialContext: func(context.Context, string, string) (net.Conn, error) {
							client, server := net.Pipe()
							go func() {
								_ = host.ServeConn(server, plugin.Flow{Host: hostname, Port: 443}, func(*http.Request) (mitm.UpstreamPlan, error) {
									return mitm.UpstreamPlan{Key: "fixture", Dial: upstream}, nil
								})
							}()
							return client, nil
						},
					}
					t.Cleanup(transport.CloseIdleConnections)
					client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
					response, err := client.Do(request)
					if err != nil {
						t.Fatal(err)
					}
					if response.StatusCode != http.StatusOK {
						body, _ := io.ReadAll(response.Body)
						response.Body.Close()
						t.Fatalf("HTTP %d: %s", response.StatusCode, body)
					}
					wantProto := 1
					if h2 {
						wantProto = 2
					}
					if response.ProtoMajor != wantProto {
						t.Fatalf("HTTP protocol=%d, want=%d", response.ProtoMajor, wantProto)
					}
					if !hasCue(t, response) {
						t.Fatal("host did not deliver an airborne cue")
					}
					upstreamConnections.Wait()
					if certificateProbes.Load() != 0 {
						t.Fatalf("unexpected TLS-only probes: %d", certificateProbes.Load())
					}
					if status := p.Report().(report); status.Totals.Started != 1 || status.Totals.Injected != 1 {
						t.Fatalf("request did not create and inject exactly one task: %+v", status.Totals)
					}
				})
			}
		}
	}
}

func TestMissingGRPCEncodingStillValidatesFrames(t *testing.T) {
	valid := zipped([]byte{8, 1})
	for _, tc := range []struct {
		name     string
		raw      []byte
		encoding string
		ok       bool
	}{
		{"missing", frame(valid, true), "", true},
		{"explicit gzip", frame(valid, true), "gzip", true},
		{"explicit other codec", frame(valid, true), "zstd", false},
		{"explicit identity", frame(valid, true), "identity", false},
		{"invalid gzip", frame([]byte{8, 1}, true), "", false},
		{"truncated gzip", frame(valid[:len(valid)-1], true), "", false},
		{"invalid flag", append([]byte{2}, frame(valid, true)[1:]...), "", false},
		{"multiple frames", append(frame(valid, true), frame(nil, false)...), "", false},
		{"decompression limit", frame(zipped(bytes.Repeat([]byte{0}, maxBody+1)), true), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decoded, err := decodeGRPC(tc.raw, http.Header{"Grpc-Encoding": {tc.encoding}})
			if (err == nil) != tc.ok || tc.ok && !bytes.Equal(decoded, []byte{8, 1}) {
				t.Fatalf("decoded=%x err=%v, want success=%v", decoded, err, tc.ok)
			}
		})
	}
}
