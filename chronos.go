// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"github.com/daeuniverse/dae/pkg/membuffer"
	"net/http"
	"slices"
	"strings"

	"github.com/daeuniverse/dae/component/mitm/plugin"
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

func selectChronos(md5, userAgent string) (target, fallbackEdition string) {
	if target := chronosVersions[md5]; target != "" {
		return target, ""
	}
	for _, target := range chronosVersions {
		if md5 == target {
			return target, "" // Already patched by this or another instance.
		}
	}
	switch {
	case strings.HasPrefix(userAgent, "bili-hd"):
		return chronosHD, "hd"
	case strings.HasPrefix(userAgent, "bili-inter"):
		return chronosInter, "inter"
	default:
		return chronosUniversal, "universal"
	}
}

type chronosWarning struct{ md5, edition string }

func (p *bilijump) firstChronosWarning(md5, edition string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := chronosWarning{md5, edition}
	if slices.Contains(p.chronosWarnings, key) {
		return false
	}
	if len(p.chronosWarnings) == 64 {
		p.chronosWarnings = p.chronosWarnings[1:]
	}
	p.chronosWarnings = append(p.chronosWarnings, key)
	return true
}

// Both ViewProgressReply variants put Chronos at field 2, with md5/file/sign
// at fields 1/2/3. Only these fields change; unrelated metadata stays intact.
// The App downloads and executes the resource. dae does not run this JavaScript.
func (p *bilijump) rewriteChronos(response *http.Response, userAgent string) {
	if response == nil || response.StatusCode != http.StatusOK || !isGRPC(response.Header) || !grpcSuccess(response) {
		return
	}
	view, err := plugin.SnapshotBody(&response.Body, maxBody, plugin.BodyMemory)
	defer view.Close()
	if err != nil || !grpcSuccess(response) {
		return
	}
	payload, err := decodeGRPC(view.Bytes(), response.Header)
	if err != nil {
		return
	}
	chronos, ok := bytesField(payload, 2)
	if !ok {
		return
	}
	md5, ok := bytesField(chronos, 1)
	if !ok || len(md5) != 32 {
		return
	}
	if _, err := hex.DecodeString(string(md5)); err != nil {
		return
	}
	if file, ok := bytesField(chronos, 2); !ok || len(file) == 0 {
		return
	}
	target, fallback := selectChronos(strings.ToLower(string(md5)), userAgent)
	updatedChronos, ok := replaceBytesFields(chronos, map[protowire.Number][]byte{
		1: appendString(nil, 1, target),
		2: appendString(nil, 2, chronosBaseURL+target+".zip"),
		3: nil, // The upstream signature cannot describe the replacement resource.
	})
	if !ok {
		return
	}
	updated, ok := replaceBytesFields(payload, map[protowire.Number][]byte{
		2: protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), updatedChronos),
	})
	if !ok || bytes.Equal(updated, payload) || len(updated)+5 > maxBody {
		return
	}
	out := make([]byte, 5, len(updated)+5)
	binary.BigEndian.PutUint32(out[1:], uint32(len(updated)))
	out = append(out, updated...)
	output, err := membuffer.Copy(out, plugin.BodyMemory)
	if err != nil {
		return
	}
	defer output.Close()
	plugin.SetResponseBody(response, output)
	response.Header.Del("Grpc-Encoding")
	response.Header.Set("Cache-Control", "private, no-store")
	if p.log != nil {
		entry := p.log.WithFields(log.Fields{"chronos": target, "original_md5": string(md5)})
		if fallback != "" {
			entry = entry.WithFields(log.Fields{"edition": fallback, "selection": "edition_fallback", "compatibility": "unverified"})
			if p.firstChronosWarning(strings.ToLower(string(md5)), fallback) {
				entry.Warn("Chronos version not in mapping; fallback resource written to response; client compatibility is unverified")
			} else {
				entry.Debug("Chronos fallback resource written to response")
			}
		} else {
			entry.WithField("selection", "version_map").Info("Chronos resource updated for automatic skipping")
		}
	}
}

// Replacements contain complete encoded fields; nil removes a field. Preserve
// every other field byte-for-byte, including its original tag encoding. Reject
// duplicate or wrongly typed target fields rather than misreading message merges.
func replaceBytesFields(raw []byte, replacements map[protowire.Number][]byte) ([]byte, bool) {
	out := make([]byte, 0, len(raw))
	seen := make(map[protowire.Number]bool)
	for len(raw) > 0 {
		num, kind, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return nil, false
		}
		size := protowire.ConsumeFieldValue(num, kind, raw[n:])
		if size < 0 {
			return nil, false
		}
		if replacement, ok := replacements[num]; ok {
			if kind != protowire.BytesType || seen[num] {
				return nil, false
			}
			seen[num] = true
			out = append(out, replacement...)
		} else {
			out = append(out, raw[:n+size]...)
		}
		raw = raw[n+size:]
	}
	return out, true
}
