// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/timeline"
	"github.com/LostAttractor/kaguya/pkg/terminaltext"
	log "github.com/sirupsen/logrus"
)

// Same CID key, D1 envelope and upsert semantics as the browser extension:
// https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/BilibiliAiSkip/content.js
const cloudSelectSQL = "/* kaguya */ SELECT data,model,title FROM bilijump WHERE cid = ? LIMIT 1;"

const cloudUpsertSQL = "INSERT INTO bilijump (aid, bid, cid, data, subtitle, title, type, model, tokens) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(cid) DO UPDATE SET data = excluded.data, subtitle = excluded.subtitle;"

type cloudStatus struct {
	Enabled     bool   `json:"enabled"`
	Writeback   bool   `json:"writeback"`
	Hits        uint64 `json:"hits"`
	Misses      uint64 `json:"misses"`
	ReadFailed  uint64 `json:"read_failed"`
	Pending     int    `json:"pending"`
	Written     uint64 `json:"written"`
	WriteFailed uint64 `json:"write_failed"`
}

type cloudRow struct {
	Data     string `json:"data"`
	Model    string `json:"model"`
	Title    string `json:"title"`
	asrEndMS uint64
}

// Check both levels: D1 can return HTTP 200 with a failed SQL statement.
// Never log server error bodies, which may echo a SQL parameter or credential.
func (p *bilijump) queryCloud(ctx context.Context, client *http.Client, sql string, params []any) ([]json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, p.conf.CloudTimeout)
	defer cancel()
	body, err := json.Marshal(struct {
		SQL    string `json:"sql"`
		Params []any  `json:"params"`
	}{sql, params})
	if err != nil {
		return nil, errors.New("invalid shared cache query")
	}
	var reply struct {
		Success bool `json:"success"`
		Result  []struct {
			Success bool              `json:"success"`
			Results []json.RawMessage `json:"results"`
		} `json:"result"`
	}
	if err := fetchJSON(ctx, client, http.MethodPost, p.conf.CloudAPIURL, "", p.conf.CloudAPIKey, body, &reply); err != nil {
		return nil, err
	}
	if !reply.Success || len(reply.Result) != 1 || !reply.Result[0].Success || reply.Result[0].Results == nil {
		return nil, errors.New("shared cache API reported an unsuccessful query")
	}
	return reply.Result[0].Results, nil
}

func (p *bilijump) lookupCloud(ctx context.Context, client *http.Client, cid uint64) ([]timeline.Segment, cloudRow, bool, error) {
	rows, err := p.queryCloud(ctx, client, cloudSelectSQL, []any{strconv.FormatUint(cid, 10)})
	if err != nil {
		return nil, cloudRow{}, false, err
	}
	if len(rows) == 0 {
		return nil, cloudRow{}, false, nil
	}
	var row cloudRow
	if len(rows) != 1 || json.Unmarshal(rows[0], &row) != nil {
		return nil, cloudRow{}, false, errors.New("invalid shared cache row")
	}
	var result struct {
		Ads      []timeline.Segment `json:"ads"`
		ASREndMS uint64             `json:"asr_end_ms"`
	}
	if json.Unmarshal([]byte(row.Data), &result) != nil || result.ASREndMS > timeline.SegmentMillis {
		return nil, cloudRow{}, false, errors.New("invalid shared cache result")
	}
	// Legacy rows have no coverage bound. Marked rows cannot contain ads beyond their ASR input.
	row.asrEndMS = result.ASREndMS
	ads, err := timeline.Normalize(result.Ads, float64(row.asrEndMS)/1000)
	if err != nil {
		return nil, cloudRow{}, false, errors.New("invalid shared cache intervals")
	}
	row.Model = terminaltext.Line(row.Model)
	if len(row.Model) > 256 {
		row.Model = ""
	}
	row.Title = terminaltext.Line(row.Title)
	if len(row.Title) > 4096 {
		row.Title = ""
	}
	return ads, row, true, nil
}

// Caller holds p.mu.
func (p *bilijump) recentCloudMissLocked(key string, state *entry, now time.Time) bool {
	if state != nil && now.Before(state.cloudMissUntil) {
		return true
	}
	meta, ok := p.metadata[key]
	return ok && now.Before(meta.expires) && now.Before(meta.cloudMissUntil)
}

// A worker queued during a ViewProgress read keeps this pointer after the read leaves the map.
type progressCloudLookup struct {
	done  chan struct{}
	state *entry
	ads   []timeline.Segment
	row   cloudRow
	hit   bool
	err   error
}

func validateCloudLookup(ads []timeline.Segment, row cloudRow, duration float64, hit bool, err error) (bool, error) {
	if hit && !asrCoversDuration(row.asrEndMS, duration) {
		hit = false
	}
	if hit && !shortVideo(duration) {
		if validationErr := validateAdvertisementDuration(ads, duration); validationErr != nil {
			return false, validationErr
		}
	}
	return hit, err
}

// Caller holds p.mu. Records each cloud query once, regardless of how many readers use it.
func (p *bilijump) finishCloudLookupLocked(ads []timeline.Segment, row cloudRow, duration float64, hit bool, err error) (bool, error) {
	hit, err = validateCloudLookup(ads, row, duration, hit, err)
	switch {
	case err != nil:
		p.cloud.ReadFailed++
		p.cloudConsecutiveReadFails++
		p.outcomes.Record("cloud_cache", "read_failed")
	case hit:
		p.cloud.Hits++
		p.cloudConsecutiveReadFails = 0
		p.outcomes.Record("cloud_cache", "hit")
	default:
		p.cloud.Misses++
		p.cloudConsecutiveReadFails = 0
		p.outcomes.Record("cloud_cache", "miss")
	}
	return hit, err
}

func (p *bilijump) recognizeWithCache(ctx context.Context, client *http.Client, task *job) ([]timeline.Segment, error) {
	if p.taskIsShort(task) {
		return nil, errRecognitionPolicyStopped
	}
	if p.conf.CloudCache {
		now := time.Now()
		if record := p.results.lookup(task.key, now); record != nil {
			value := record.Result()
			p.mu.Lock()
			duration := cmp.Or(task.entry.Duration, value.Duration)
			usable := record.Valid() && !shortVideo(duration) && value.validDuration(duration) && timeline.Validate(value.Ads, duration) == nil
			if usable {
				if !timeline.ValidDuration(task.entry.Duration) && timeline.ValidDuration(value.Duration) {
					task.entry.Duration = value.Duration
					task.entry.MetadataSource = "local_cache"
				}
				task.entry.Source = "cache"
				task.entry.result = record
				task.entry.expires = value.Expires
				task.entry.RecognitionWindow = timeline.Window{End: value.ASREndMS}
				task.entry.finishCacheLookup()
				p.mu.Unlock()
				return value.Ads, nil
			}
			p.mu.Unlock()
		}
		p.mu.Lock()
		recentMiss := p.recentCloudMissLocked(task.key, task.entry, now)
		if recentMiss {
			task.entry.finishCacheLookup()
		}
		p.mu.Unlock()
		if recentMiss {
			if p.conf.APIURL == "" {
				return nil, &failure{kind: "cache_miss", retryable: true, message: "shared cache has no result; configure api_url and model for local recognition"}
			}
			return p.recognize(ctx, client, task)
		}
		p.stage(task, "cloud_cache")
		var ads []timeline.Segment
		var row cloudRow
		var hit, shared bool
		var err error
		if lookup := task.progressCloud; lookup != nil {
			select {
			case <-ctx.Done():
				return nil, requestFailure("cloud_cache", ctx.Err(), "")
			case <-lookup.done:
				ads, row, hit, err = lookup.ads, lookup.row, lookup.hit, lookup.err
				// The caller's ViewProgress deadline or cancellation must not exhaust the worker's budget.
				shared = !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled)
			}
		}
		if !shared {
			ads, row, hit, err = p.lookupCloud(ctx, client, task.video.CID)
		}
		if hit && (len(ads) > 0 || row.asrEndMS != 0) {
			p.resolveResultDuration(ctx, client, task)
		}
		p.mu.Lock()
		wasHit := hit
		if shared {
			hit, err = validateCloudLookup(ads, row, task.entry.Duration, hit, err)
		} else {
			hit, err = p.finishCloudLookupLocked(ads, row, task.entry.Duration, hit, err)
		}
		if hit {
			task.entry.Source, task.entry.Model = "cloud", row.Model
			task.entry.RecognitionWindow = timeline.Window{End: row.asrEndMS}
			if task.entry.Title == "" {
				task.entry.Title = row.Title
			}
		} else {
			if wasHit && err != nil {
				task.entry.Stage, task.entry.StageStartedAt = "cloud_cache", time.Now()
			}
			task.entry.finishCacheLookup()
		}
		snapshot := task.entry.snapshot()
		p.mu.Unlock()
		if hit {
			return ads, nil
		}
		if ctx.Err() != nil {
			return nil, requestFailure("cloud_cache", ctx.Err(), "")
		}
		if err != nil {
			if p.conf.APIURL == "" {
				return nil, requestFailure("cloud_cache", err, "")
			}
			p.logTask(log.WarnLevel, "shared cache unavailable; continuing with local recognition", snapshot, log.Fields{"error": err.Error(), "configured_model": terminaltext.Line(p.conf.Model)})
		}
		if p.conf.APIURL == "" {
			return nil, &failure{kind: "cache_miss", retryable: true, message: "shared cache has no result; configure api_url and model for local recognition"}
		}
		if err == nil {
			p.logTask(log.InfoLevel, "shared cache miss; continuing with local recognition", snapshot, log.Fields{"configured_model": terminaltext.Line(p.conf.Model)})
		}
	}
	return p.recognize(ctx, client, task)
}

// Called after publishing success and closing done. Cache write latency/failure
// cannot delay an awaiting danmaku response or turn a successful task into a
// recognition failure. The existing worker bounds concurrency and activation
// cancellation stops the write; no detached goroutine or retry loop is needed.
func (p *bilijump) storeCloud(ctx context.Context, client *http.Client, task *job, ads []timeline.Segment) {
	p.mu.Lock()
	if task.entry.CloudWrite != "pending" {
		p.mu.Unlock()
		return
	}
	snapshot := task.entry.snapshot()
	endMS := task.entry.asrEndMS()
	p.mu.Unlock()
	type cloudAd struct {
		Start       float64 `json:"start_time"`
		End         float64 `json:"end_time"`
		ProductName string  `json:"product_name"`
		AdContent   string  `json:"ad_content"`
	}
	result := struct {
		Ads      []cloudAd `json:"ads"`
		Msg      string    `json:"msg"`
		ASREndMS uint64    `json:"asr_end_ms,omitzero"`
	}{Ads: make([]cloudAd, 0, len(ads)), Msg: "未识别到广告", ASREndMS: endMS}
	if len(ads) > 0 {
		result.Msg = "识别到广告"
	}
	for _, ad := range ads {
		result.Ads = append(result.Ads, cloudAd{Start: ad.Start, End: ad.End, ProductName: ad.ProductName, AdContent: ad.Summary})
	}
	data, _ := json.Marshal(result) // All intervals were already validated.
	writeStarted := time.Now()
	p.logTask(log.InfoLevel, "saving recognition result to shared cache", snapshot, nil)
	recognitionType := "字幕"
	if snapshot.TranscriptSource != "" && snapshot.TranscriptSource == p.conf.ASRProvider {
		recognitionType = "音频"
	}
	// Validate after preparation and logging, which may overlap revocation.
	p.mu.Lock()
	if endMS != 0 && p.entries[task.key] != task.entry {
		p.applyMetadataLocked(task.key, task.entry)
		p.updateResultLocked(task.entry)
	}
	if task.entry.State != stateSuccess || task.entry.result != nil && !task.entry.result.Valid() || shortVideo(task.entry.Duration) || timeline.Validate(ads, task.entry.Duration) != nil {
		task.entry.CloudWrite = skipInvalidResult
		if shortVideo(task.entry.Duration) {
			task.entry.CloudWrite = skipShortVideo
		}
		p.cloud.Pending--
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()
	var tokens *int64
	if snapshot.Usage != nil {
		tokens = snapshot.Usage.TotalTokens
	}
	_, err := p.queryCloud(ctx, client, cloudUpsertSQL, []any{
		strconv.FormatUint(snapshot.AID, 10), snapshot.BVID, strconv.FormatUint(snapshot.CID, 10),
		string(data), "", snapshot.Title, recognitionType, snapshot.Model, tokens,
	})
	p.mu.Lock()
	p.cloud.Pending--
	switch {
	case ctx.Err() != nil:
		task.entry.CloudWrite = "canceled"
	case err != nil:
		task.entry.CloudWrite, task.entry.CloudError = "failed", err.Error()
		p.cloud.WriteFailed++
		p.outcomes.Record("cloud_cache", "write_failed")
	default:
		task.entry.CloudWrite = "saved"
		p.cloud.Written++
		p.outcomes.Record("cloud_cache", "written")
	}
	snapshot = task.entry.snapshot()
	p.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	fields := log.Fields{"write_elapsed": time.Since(writeStarted).Round(time.Millisecond).String()}
	if err != nil {
		fields["error"] = err.Error()
		p.logTask(log.WarnLevel, "shared cache write failed; recognition result retained", snapshot, fields)
	} else {
		p.logTask(log.InfoLevel, "recognition result saved to shared cache", snapshot, fields)
	}
}
