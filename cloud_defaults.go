// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

// Public shared-cache client configuration distributed with the browser extension:
// https://github.com/qingmeng1/bilijump-ai/blob/dcfb430b542ff6a947063398e8c45fc150f24e9f/BilibiliAiSkip/background.js#L359
// The default token is used only for the exact upstream endpoint. Custom
// endpoints receive only explicitly configured credentials.
const (
	defaultCloudAPIURL = "https://api.cloudflare.com/client/v4/accounts/34c49ed8e1d2bd41c330fb65de4c5890/d1/database/c1ad567a-2375-49b4-83e2-d1de52a0902f/query"
	defaultCloudAPIKey = "Dmlpe9TkvsvBCE0N-FkqeRkN5ANCyHTnUSnAtGCH"
)
