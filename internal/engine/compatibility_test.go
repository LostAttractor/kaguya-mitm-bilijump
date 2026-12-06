// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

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

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	mitmca "github.com/LostAttractor/kaguya/component/ca"
	"github.com/LostAttractor/kaguya/component/mitm"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/config_parser"
	"github.com/LostAttractor/kaguya/plugins/surge"
)

func TestRoutingPrerequisitesMatchSurgeModule(t *testing.T) {
	// The upstream module intentionally rejects alternate API hosts instead
	// of including them in MITM. Keep the native plugin's prerequisite policy
	// aligned with the independently parsed sgmodule, without other ad rules.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "prereq.sgmodule"), []byte(`[Rule]
DOMAIN,api.biliapi.com,REJECT,pre-matching,extended-matching
DOMAIN,app.biliapi.com,REJECT,pre-matching,extended-matching
DOMAIN,api.biliapi.net,REJECT,pre-matching,extended-matching
DOMAIN,app.biliapi.net,REJECT,pre-matching,extended-matching
[MITM]
hostname = grpc.biliapi.net, app.bilibili.com, api.bilibili.com, www.bilibili.com
`), 0600); err != nil {
		t.Fatal(err)
	}
	sections, err := config_parser.Parse(`surge { module { prereq: 'file:prereq.sgmodule' } }`)
	if err != nil {
		t.Fatal(err)
	}
	configured, err := surge.Configure(plugin.Spec{ID: "surge", Type: "surge", Config: sections[0]})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := configured.PrepareFunc()(t.Context(), plugin.ResourceServices{BaseDir: dir, HTTPClient: http.DefaultClient})
	if err != nil {
		t.Fatal(err)
	}
	got, want := plan(), prepared.Plan
	// The native implementation can now answer from its danmaku cache, so it
	// must run before routing even though the capture domains remain identical.
	if got.HTTP[0].PreserveRoute {
		t.Fatal("cached responses were declared unable to answer locally")
	}
	want.HTTP[0].PreserveRoute = false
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
					p := newTestPlugin(t, conf)
					startWorker(t, p, fixtureClient(t, func(*http.Request) (*http.Response, error) {
						return modelResponse(`{"ads":[{"start_time":10,"end_time":20}]}`), nil
					}, nil))
					host, err := mitm.New(mitm.Options{Authority: authority, UpstreamTLSConfig: &tls.Config{RootCAs: roots}}, mitm.Instance{ID: "native", Type: "bilijump", Plugin: p.instance(), Plan: plan()})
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
							// Finish recognition during the simulated upstream latency.
							state := p.enqueue("", "", biliwire.Video{Aid: 100, CID: 200})
							await(t, state.done)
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

func TestDanmakuCacheThroughPublicHost(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca.key")
	if err := mitmca.Generate(certFile, keyFile, "bilijump cache", time.Hour); err != nil {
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
	for _, h2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("h2=%v", h2), func(t *testing.T) {
			const hostname = "grpc.biliapi.net"
			p := newTestPlugin(t, testConfig(t))
			host, err := mitm.New(mitm.Options{Authority: authority, UpstreamTLSConfig: &tls.Config{RootCAs: roots}}, mitm.Instance{ID: "native", Type: "bilijump", Plugin: p.instance(), Plan: plan()})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = host.Close() })
			var upstreamConnections sync.WaitGroup
			var routes, dials atomic.Int32
			t.Cleanup(upstreamConnections.Wait)
			upstream := func(context.Context, string, string) (net.Conn, error) {
				dials.Add(1)
				client, server := net.Pipe()
				upstreamConnections.Go(func() {
					defer server.Close()
					cfg := authority.TLSConfig(hostname)
					cfg.NextProtos = []string{"http/1.1"}
					conn := tls.Server(server, cfg)
					_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
					r, err := http.ReadRequest(bufio.NewReader(conn))
					if err != nil {
						t.Error(err)
						return
					}
					_, err = io.Copy(io.Discard, r.Body)
					r.Body.Close()
					if err != nil {
						t.Error(err)
						return
					}
					response := rangeResponse([]uint64{0, 120000, 360000})
					raw, _ := io.ReadAll(response.Body)
					response.Body.Close()
					payload, err := decodeFixture(t, raw, response.Header)
					if err != nil {
						t.Error(err)
						return
					}
					response.Body = io.NopCloser(bytes.NewReader(zipped(frame(zipped(payload), true))))
					response.Header.Set("Content-Encoding", "gzip")
					response.Header.Set("Grpc-Encoding", "gzip")
					response.ProtoMajor, response.ProtoMinor = 1, 1
					response.ContentLength = -1
					response.TransferEncoding = []string{"chunked"}
					response.Close = true
					if err := response.Write(conn); err != nil {
						t.Error(err)
					}
					response.Body.Close()
				})
				return client, nil
			}
			transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, ForceAttemptHTTP2: h2,
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					client, server := net.Pipe()
					go func() {
						_ = host.ServeConn(server, plugin.Flow{Host: hostname, Port: 443}, func(*http.Request) (mitm.UpstreamPlan, error) {
							routes.Add(1)
							return mitm.UpstreamPlan{Key: "fixture", Dial: upstream}, nil
						})
					}()
					return client, nil
				},
			}
			t.Cleanup(transport.CloseIdleConnections)
			client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
			for _, cached := range []bool{false, true} {
				request := biliwire.DMRequest{Index: 1, PullMode: 1}
				wantRules, wantComments := shortPartitionTable(), []uint64{10000}
				var wantCues []timeline.Cue
				if cached {
					cacheDanmakuAds(t, p, "", "", 200, []timeline.Segment{{Start: 30, End: 42}})
					request.Index, request.PS, request.PE = 0, 30000, 45000
					wantRules, wantComments = nil, []uint64{40000}
					wantCues = []timeline.Cue{{At: 32000, End: 42000}}
				}
				response, err := client.Do(rangeRequest(t, 200, request))
				if err != nil {
					t.Fatal(err)
				}
				wantProto := 1
				if h2 {
					wantProto = 2
				}
				if response.StatusCode != http.StatusOK || response.ProtoMajor != wantProto {
					response.Body.Close()
					t.Fatalf("cached=%t: status=%d protocol=%s", cached, response.StatusCode, response.Proto)
				}
				rules, comments, cues := cachedResponseData(t, response)
				if !reflect.DeepEqual(rules, wantRules) || !reflect.DeepEqual(comments, wantComments) || !reflect.DeepEqual(cues, wantCues) || response.Trailer.Get("Grpc-Status") != "0" {
					t.Fatalf("cached=%t: rules=%v comments=%v cues=%v trailer=%v", cached, rules, comments, cues, response.Trailer)
				}
			}
			upstreamConnections.Wait()
			if routes.Load() != 1 || dials.Load() != 1 {
				t.Fatalf("cache hit reached upstream: routes=%d dials=%d", routes.Load(), dials.Load())
			}
		})
	}
}
