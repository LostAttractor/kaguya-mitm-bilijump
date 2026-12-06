// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package engine

import (
	"bytes"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/LostAttractor/kaguya-mitm-bilijump/internal/biliwire"
	"github.com/LostAttractor/kaguya/component/plugin"
	log "github.com/sirupsen/logrus"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	viewProgressPath      = "/bilibili.app.view.v1.View/ViewProgress"
	viewUniteProgressPath = "/bilibili.app.viewunite.v1.View/ViewProgress"

	// Pin the client resource alongside the version map, rather than tracking master.
	chronosBaseURL   = "https://raw.githubusercontent.com/kokoryh/chronos/69a8996b1f1311b606021e3f194b0390280ab618/"
	chronosUniversal = "e5a968f1a5055bbe5c12e67b100a6dcb"
	chronosHD        = "f993a054969a4f6ae6b20a65f1292e47"
	chronosInter     = "8c3feda2e92bf60e8a7aeade1a231586"
)

// Version pairs from Sparkle's handleChronos:
// https://github.com/kokoryh/Sparkle/blob/a4e25fb8befb8e91d20b131e92b5396507fc6b7a/src/script/bilibili/protobuf/handler.ts
var chronosVersions = map[string]string{
	"45b564f5ba1fdd3746406937059addd8": chronosUniversal,                   // universal 3.8.20
	"c29bd8f2b64a8f57f49c3622c0f763db": "ecca73e42e160074e0caf4b3ddb54a52", // universal 3.6.4
	"c218977c14e5dfdafd51edf3ae49ed02": chronosHD,                          // HD 3.8.7
	"8232ffb6ee43b687b5fe5add5b3e97de": "feaca416bbc1174b8e935cf87ff8f0b5", // HD 3.6.3
	"325e7073ffc6fb5263682fecdcd1058f": "932002070dc1b51241198a074d2279fc", // HD 2.7.4
	"3a14beddd23328eaddfe9f0eb048d713": chronosInter,                       // international 2.7.3
}

func selectChronos(md5 string) string {
	if target := chronosVersions[md5]; target != "" {
		return target
	}
	for _, target := range chronosVersions {
		if md5 == target {
			return target // Already patched by this or another instance.
		}
	}
	return ""
}

func (p *bilijump) firstChronosWarning(md5 string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if slices.Contains(p.chronosWarnings, md5) {
		return false
	}
	if len(p.chronosWarnings) == 64 {
		p.chronosWarnings = p.chronosWarnings[1:]
	}
	p.chronosWarnings = append(p.chronosWarnings, md5)
	return true
}

// Both ViewProgressReply variants put Chronos at field 2, with md5/file/sign
// at fields 1/2/3. Only these fields change; unrelated metadata stays intact.
// The App downloads and executes the resource. Kaguya does not run this JavaScript.
func (p *bilijump) rewriteChronos(logger *log.Entry, tr *plugin.TraceRecorder, response *plugin.HTTPResponse) {
	if logger == nil {
		logger = p.log
	}
	pass := func(reason string) { p.recordTrace(tr, "view_progress", "pass", "pass", reason) }
	message, ok := biliwire.ReadResponse(response)
	if !ok {
		pass("skip:unreadable_chronos")
		return
	}
	defer message.Close()
	payload := message.Payload()
	chronos, ok := biliwire.BytesField(payload, 2)
	if !ok {
		pass("pass:no_chronos")
		return
	}
	md5, ok := biliwire.BytesField(chronos, 1)
	if !ok || len(md5) != 32 {
		pass("pass:invalid_chronos")
		return
	}
	if _, err := hex.DecodeString(string(md5)); err != nil {
		pass("pass:invalid_chronos")
		return
	}
	if file, ok := biliwire.BytesField(chronos, 2); !ok || len(file) == 0 {
		pass("pass:invalid_chronos")
		return
	}
	version := strings.ToLower(string(md5))
	target := selectChronos(version)
	if target == "" {
		p.recordTrace(tr, "view_progress", "chronos_unknown", "pass", "skip:unknown_chronos")
		tr.SetAttr("chronos_md5", version)
		if logger != nil {
			entry := logger.WithFields(log.Fields{"original_md5": version, "selection": "unknown_version", "compatibility": "unverified"})
			if p.firstChronosWarning(version) {
				entry.Warn("Chronos version not in mapping; original resource preserved; automatic skipping compatibility is unverified")
			} else {
				entry.Debug("Unknown Chronos resource preserved")
			}
		}
		return
	}
	updatedChronos, ok := biliwire.ReplaceBytesFields(chronos, map[protowire.Number][]byte{
		1: biliwire.AppendString(nil, 1, target),
		2: biliwire.AppendString(nil, 2, chronosBaseURL+target+".zip"),
		3: nil, // The upstream signature cannot describe the replacement resource.
	})
	if !ok {
		pass("pass:chronos_incompatible")
		return
	}
	updated, ok := biliwire.ReplaceBytesFields(payload, map[protowire.Number][]byte{
		2: protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), updatedChronos),
	})
	if !ok || bytes.Equal(updated, payload) {
		pass("pass:chronos_unchanged")
		return
	}
	if !biliwire.WriteResponse(response, p.budget, updated) {
		pass("skip:write_failed")
		return
	}
	p.recordTrace(tr, "view_progress", "chronos_patched", "patched", "patch:chronos")
	tr.SetAttr("chronos_md5", target)
	if logger != nil {
		logger.WithFields(log.Fields{"chronos": target, "original_md5": version, "selection": "version_map"}).Info("Chronos resource updated for automatic skipping")
	}
}
