// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"io"
	"sync/atomic"
	"testing"
	"time"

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
			state := p.enqueue("client", "", video{Aid: 100, CID: 200})
			progress := beginDanmakuForTest(t, p, state)
			state.State, state.ads = stateSuccess, []segment{{300, 420}}
			storage := &failingCookieStorage{}
			storage.fail.Store(true)
			storage.failRead.Store(true)
			p.cookies.storage = storage
			if action == "cookie save" {
				p.cookies.loaded, p.cookies.revision = true, 1
			}
			hook := &reportLogHook{plugin: p}
			logger := log.New()
			logger.SetOutput(io.Discard)
			logger.AddHook(hook)
			p.log = log.NewEntry(logger)
			p.cookies.log = p.log
			done := make(chan struct{})
			go func() {
				defer close(done)
				switch action {
				case "enqueue":
					p.enqueue("client", "", video{Aid: 100, CID: 201})
				case "danmaku":
					p.recordDanmaku(progress, 1, danmakuResponse{valid: true})
				case "cookie restore":
					selectTestCookie(p, "192.0.2.1")
				case "cookie save":
					_ = p.cookies.flush()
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
