// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya/pkg/config_parser"
)

func TestLegacyWaitConfiguration(t *testing.T) {
	for _, setting := range []string{"", "0s", "20s", "120s", "-1s", "121s"} {
		text := "bilijump { task_timeout: 120s"
		if setting != "" {
			text += " wait_timeout: " + setting
		}
		sections, err := config_parser.Parse(text + " }")
		if err != nil {
			t.Fatal(err)
		}
		conf, err := parseConfig(sections[0])
		if err != nil {
			t.Fatal(err)
		}
		want, _ := time.ParseDuration(setting)
		if conf.WaitTimeout != want || (conf.validate() == nil) != (want >= 0 && want <= conf.TaskTimeout) {
			t.Fatalf("wait_timeout=%q parsed=%s", setting, conf.WaitTimeout)
		}
	}
}

func TestLegacyWaitUsesRemainingRequestBudget(t *testing.T) {
	for _, tc := range []struct{ wait, upstream time.Duration }{
		{}, {wait: time.Second}, {wait: time.Second, upstream: 600 * time.Millisecond}, {wait: time.Second, upstream: 1500 * time.Millisecond},
	} {
		synctest.Test(t, func(t *testing.T) {
			conf := testConfig(t)
			conf.WaitTimeout = tc.wait
			p := newTestPlugin(t, conf) // Leave recognition queued.
			original := dmResponse()
			want, err := io.ReadAll(original.Body)
			original.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			started := time.Now()
			response := callMobile(t, p, dmRequest(t.Context(), 200, 1), func(r *http.Request) (*http.Response, error) {
				r.Body.Close()
				time.Sleep(tc.upstream)
				return dmResponse(), nil
			})
			got, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || !bytes.Equal(got, want) || time.Since(started) != max(tc.wait, tc.upstream) {
				t.Fatalf("wait=%s upstream=%s elapsed=%s: changed or delayed fallback: %v", tc.wait, tc.upstream, time.Since(started), err)
			}
		})
	}
}

func TestLegacyWaitCancellationAndSharedCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conf := testConfig(t)
		conf.WaitTimeout = time.Second
		p := newTestPlugin(t, conf)
		entered, release := make(chan struct{}), make(chan struct{})
		stop := startWorker(t, p, fixtureClient(t, func(r *http.Request) (*http.Response, error) {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			return modelResponse(`{"ads":[{"start_time":10,"end_time":20}]}`), nil
		}, nil))
		defer stop()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first, second := make(chan *http.Response, 1), make(chan *http.Response, 1)
		go func() { first <- callMobile(t, p, dmRequest(ctx, 200, 1), nil) }()
		go func() { second <- callMobile(t, p, dmRequest(t.Context(), 200, 1), nil) }()
		<-entered
		synctest.Wait()
		for _, returned := range []chan *http.Response{first, second} {
			select {
			case response := <-returned:
				response.Body.Close()
				t.Fatal("legacy response did not wait for recognition")
			default:
			}
		}
		cancel()
		synctest.Wait()
		select {
		case response := <-first:
			if hasCue(t, response) {
				t.Fatal("canceled request received an unfinished result")
			}
		default:
			t.Fatal("cancellation did not release its waiter")
		}
		select {
		case response := <-second:
			response.Body.Close()
			t.Fatal("canceling one request released the other waiter")
		default:
		}
		close(release)
		synctest.Wait()
		if !hasCue(t, <-second) {
			t.Fatal("shared recognition did not complete for the other waiter")
		}
	})
}

func TestLegacyWaitEndsOnRecognitionFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conf := testConfig(t)
		conf.WaitTimeout = time.Second
		p := newTestPlugin(t, conf)
		stop := startWorker(t, p, fixtureClient(t, func(*http.Request) (*http.Response, error) {
			time.Sleep(250 * time.Millisecond)
			return nil, errors.New("fixture model failure")
		}, nil))
		defer stop()
		started := time.Now()
		response := callMobile(t, p, dmRequest(t.Context(), 200, 1), nil)
		if hasCue(t, response) || time.Since(started) != 250*time.Millisecond {
			t.Fatalf("failed task kept waiting: elapsed=%s", time.Since(started))
		}
	})
}

func TestRangeModesIgnoreLegacyWait(t *testing.T) {
	for _, mode := range []uint64{1, 2} {
		for _, cloud := range []bool{false, true} {
			t.Run(fmt.Sprintf("mode=%d/cloud=%t", mode, cloud), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					conf := testConfig(t)
					conf.WaitTimeout, conf.CloudCache = time.Minute, cloud
					p := newTestPlugin(t, conf)
					started := time.Now()
					rules, _ := readRange(t, callRange(t, p, 200, biliwire.DMRequest{Index: 1, PullMode: mode}, []uint64{0, 120000, 360000}))
					var wantWait time.Duration
					if cloud {
						wantWait = conf.CloudTimeout
					}
					if !reflect.DeepEqual(rules, shortPartitionTable()) || time.Since(started) != wantWait {
						t.Fatalf("legacy wait affected range mode: rules=%v elapsed=%s", rules, time.Since(started))
					}
					started = time.Now()
					rules, _ = readRange(t, callRange(t, p, 200, biliwire.DMRequest{PS: 30000, PE: 45000, PullMode: mode}, nil))
					if len(rules) != 0 || time.Since(started) != 0 {
						t.Fatalf("explicit interval waited: rules=%v elapsed=%s", rules, time.Since(started))
					}
				})
			})
		}
	}
}

func TestLegacyPullModeZeroWaitsForCloudHitWhenWaitTimeoutZero(t *testing.T) {
	conf := cloudTestConfig(t)
	conf.CloudWriteback = false
	conf.WaitTimeout = 0
	p := newTestPlugin(t, conf)
	p.recordMetadata("192.0.2.1", "", biliwire.Video{Aid: 100, CID: 200}, observedMetadata{Duration: 720})
	entered, release := make(chan struct{}), make(chan struct{})
	stop := startWorker(t, p, &http.Client{Transport: cacheTransport(t, func(r *http.Request, _ cacheQuery) (*http.Response, error) {
		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		return d1Response(map[string]any{"data": `{"ads":[{"start_time":10,"end_time":20}]}`}), nil
	}, nil)})
	defer stop()

	returned := make(chan *http.Response, 1)
	go func() { returned <- callMobile(t, p, dmRequest(t.Context(), 200, 1), nil) }()
	await(t, entered)
	select {
	case resp := <-returned:
		resp.Body.Close()
		t.Fatal("pull_mode=0 did not wait for in-flight cloud cache lookup")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	if !hasCue(t, <-returned) {
		t.Fatal("pull_mode=0 missed cloud hit cue")
	}
}
