# Bilijump API Review Notes

Review date: 2026-09-08. Scope: existing mobile capture, video and subtitle metadata, background recognition, caching, segmented danmaku injection and Chronos rewriting. Work on active push has stopped; broadcast observation, counters, CLI/JSON status and related investigation documents have been removed.

The basis is the user-provided [pskdje/bilibili-API-collect](https://github.com/pskdje/bilibili-API-collect/tree/271b123a083698bf576101c21f534b3418768a43), pinned to `271b123a083698bf576101c21f534b3418768a43`. It is archived reverse-engineering material and is not guaranteed to cover the current App; where the documentation is missing something or conflicts with observed behavior, known compatible behavior is not changed on that basis.

## Fixed issues

| Item | Original problem | Current handling |
| --- | --- | --- |
| Multiple subtitle tracks | `DmView` and web response observation took only the first track and missed later tracks when the first had no usable URL | Scan all tracks, skipping invalid URLs; prefer non-translated tracks, the original language and CC subtitles, keeping server order when conditions are equal |
| Video matching the subtitles | Web observation did not fully verify the returned AID/BVID; a missing `code` was treated as success through its zero value | Verify the returned AID/BVID/CID; observed responses must have a matching CID and an explicitly successful API code; background queries also reject mismatched IDs |
| No-subtitle response | The documentation allows omitting the `subtitle` object when there are no subtitles, but the original implementation always reported a missing field | Recognized as no subtitles when AID/CID and access evidence are complete; responses without access evidence, incomplete objects or verification responses are still not treated as no subtitles |
| Subtitle URL updates | After a saved URL failed to download, a new URL could not resume the task early | A newly observed different URL can recover from subtitle discovery/download failures; at most one recovery per task, without rerunning successful results or model-stage failures |
| Verification responses | `data.v_voucher` with HTTP 200 and `code=0` was classified as a missing Cookie or an ordinary metadata error | Explicitly report that verification is required and enter the instance-wide shared cooldown; the voucher value is not logged |
| Disabled danmaku | Injection logic ignored `DmSegMobileReply.state` | Nonzero, duplicate or wrongly typed state fields all keep the original response and do not increase the injection count |

Subtitle fields and enums are based on [DmViewReply, VideoSubtitle, SubtitleItem](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/grpc_api/bilibili/community/service/dm/v1/dm.proto) and the [web player response](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/docs/video/player.md). Track priority is this plugin's selection policy, not a server ordering guarantee. A failed URL download is not automatically assumed to mean expiry; only an actually observed new URL triggers early recovery.

Verification responses are based on the [WBI documentation](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/docs/misc/sign/wbi.md). The cooldown does not complete verification automatically, nor does it guarantee lifting HTTP 412. Background API requests still use the outbound chosen by dae.

## Verified without field mismatches

| Feature | Review result |
| --- | --- |
| `DmSegMobile` / `DmView` requests | pid/oid/type are fields 1/2/3; field 4 is segment_index only in segment requests, while field 4 of DmView is spmid |
| Segmented danmaku | Six minutes per segment; progress is in milliseconds, and the action of an ordinary DanmakuElem is field 10; actions are appended only to the requested segment, keeping original danmaku, unknown fields and trailers |
| `PlayView` / `PlayViewUnite` duration | timelength is field 3 of VideoInfo/VodInfo in reply field 1; converted from milliseconds, rejecting recognized preview/restricted playback info |
| `View` / web video info | Uses Page.duration of the matching CID; a multi-part video's total duration is not taken as the current part's duration |
| Both `ViewProgress` versions | Chronos is field 2, and md5/file/sign are its fields 1/2/3; unknown fields are kept as is |
| Cloud cache | The Bilibili reverse-engineering documentation does not describe Bilijump's D1 API; it was checked separately against the browser extension's per-CID query, two-level success status and upsert format, and offline cloud fixtures still pass |

Corresponding protocols: [playurl](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/grpc_api/bilibili/app/playurl/v1/playurl.proto), [playerunite](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/grpc_api/bilibili/app/playerunite/v1/playerunite.proto), [View](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/grpc_api/bilibili/app/view/v1/view.proto), [ViewUnite](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/grpc_api/bilibili/app/viewunite/v1/viewunite.proto). The cloud cache was checked against the [pinned version of the Bilijump extension](https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/BilibiliAiSkip/content.js).

The archived [VideoVod](https://github.com/pskdje/bilibili-API-collect/blob/271b123a083698bf576101c21f534b3418768a43/grpc_api/bilibili/playershared/playershared.proto#L899) declares aid/cid as int32, but CIDs in actual logs already exceed the 32-bit range. They are therefore still read as 64-bit with range checks; 32-bit fields must not be generated mechanically from that version.

Not all of weight=11, attr=1310724 and fields 25/26/27 used by airborne actions can be confirmed from that archive. Of these, weight exceeds the normal range in the archive's comments, and the extension fields are not all listed; these values come from the [Surge script](https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/script/bilijump.protobuf.request.js) currently in use and are kept for now. Absence from old documentation does not mean the current client lacks support, and the presence of fields does not mean automatic skipping is verified.

## Chronos resources and remaining improvements

This review actually downloaded [the six ZIPs at 69a8996](https://github.com/kokoryh/chronos/tree/69a8996b1f1311b606021e3f194b0390280ab618) that the code pins, without executing the code inside. All of the following files are valid ZIPs, and their actual MD5 values match the file names and the values in rewritten responses:

- `8c3feda2e92bf60e8a7aeade1a231586.zip`
- `932002070dc1b51241198a074d2279fc.zip`
- `e5a968f1a5055bbe5c12e67b100a6dcb.zip`
- `ecca73e42e160074e0caf4b3ddb54a52.zip`
- `f993a054969a4f6ae6b20a65f1292e47.zip`
- `feaca416bbc1174b8e935cf87ff8f0b5.zip`

Passing resource integrity checks does not mean runtime compatibility between unknown Chronos versions and iOS 9.10.0 has passed. Unknown versions still use the existing branch fallback and are explicitly marked as compatibility-unverified. This is the part of automatic skipping that still requires client evidence.

A worthwhile follow-up improvement is adding title and part metadata observation for the newer `viewunite.v1.View/View`, further reducing dependence on the web API. The newer PlayViewUnite duration is already supported, but title/page observation mainly covers the older View; this is a coverage gap, not a field-reading error in supported interfaces.

A WBI signature cache is also worth evaluating. The player documentation marks the signature as optional, while the WBI documentation records that some requests without a signature return verification information, so not every current 412 can be attributed to a missing signature. This round first recognizes verification responses correctly and reuses client metadata, without adding a path that requests nav for every task.

The persistent cache stores only hashed keys, intervals and expiry times, so the original task's model source, title and stage history cannot be restored after a restart. Further status improvements could upgrade the cache format separately to keep the necessary diagnostics; for now the existing disk format and credential isolation remain.

## Verification limits

Regression tests cover multi-track selection, wrong video identity, a missing subtitle object, HTTP 200 verification responses and the shared cooldown, both orderings of subtitle URL updates, preserving original bytes when danmaku is disabled, and 64-bit IDs. Existing tests for the cloud cache, HTTP/1.1 and HTTP/2, gzip, trailers, cancellation and credential isolation still run.

Capture domains, ports, the original outbound and eBPF direct logic are unchanged. No broadcast connection capture, timed retries or active player refresh behavior has been added. The configuration and limits of the optional audio transcription are described in the [usage guide](configuration.md#audio-transcription-asr). Danmaku segments already returned during first playback still cannot be updated; this is a limit of the current segment-response injection approach. [Segment observation and best-effort cross-segment skipping](configuration.md) were added later: when an ad still extends into a newly requested segment and no cue for that ad was returned in an earlier segment, an action jumping to the end of the ad is appended at the start of that segment; logs and status only describe observed responses and possible catch-up opportunities, without inferring that the client has loaded or executed anything.
