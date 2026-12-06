// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/session"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	log "github.com/sirupsen/logrus"
)

type reportLogHook struct {
	plugin *bilijump
	calls  atomic.Int32
}

func (*reportLogHook) Levels() []log.Level { return log.AllLevels }

func (h *reportLogHook) Fire(*log.Entry) error {
	h.plugin.Report()
	h.calls.Add(1)
	return nil
}

func TestLogHooksCanReadStatus(t *testing.T) {
	for _, action := range []string{"enqueue", "danmaku", "cookie restore", "cookie save"} {
		t.Run(action, func(t *testing.T) {
			p := newTestPlugin(t, testConfig(t))
			state := p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 200})
			progress := beginDanmakuForTest(t, p, state)
			state.State, state.ads = stateSuccess, []timeline.Segment{{Start: 300, End: 420}}
			state.expires = time.Now().Add(time.Hour)
			storage := &failingCookieStorage{Storage: cookieTestStorage(t)}
			storage.fail.Store(true)
			storage.failRead.Store(action == "cookie restore")
			hook := &reportLogHook{plugin: p}
			logger := log.New()
			logger.SetOutput(io.Discard)
			logger.AddHook(hook)
			p.log = log.NewEntry(logger)
			var err error
			p.cookies, err = session.New(t.Context(), true, "", storage, nil, p.log)
			if err != nil {
				t.Fatal(err)
			}
			if action == "cookie save" {
				selectTestCookie(p, "192.0.2.1", "SESSDATA=fixture")
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				switch action {
				case "enqueue":
					p.enqueue("client", "", biliwire.Video{Aid: 100, CID: 201})
				case "danmaku":
					p.recordDanmaku(p.taskKey("client", "", biliwire.Video{Aid: 100, CID: 200}), progress, 1, biliwire.DanmakuResult{Window: timeline.SegmentWindow(1)})
				case "cookie restore":
					selectTestCookie(p, "192.0.2.1")
				case "cookie save":
					_ = p.cookies.Flush()
				}
			}()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("logging a diagnostic deadlocked a status snapshot")
			}
			if hook.calls.Load() == 0 {
				t.Fatal("fixture did not exercise a diagnostic")
			}
		})
	}
}
