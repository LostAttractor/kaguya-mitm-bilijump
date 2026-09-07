// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import "time"

// Report exposes workload counts, never video identities, cookies or API keys.
func (p *bilijump) Report() any {
	status := struct {
		Queued  int `json:"queued"`
		Pending int `json:"pending"`
		Cached  int `json:"cached"`
		Retry   int `json:"retry"`
	}{}
	p.mu.Lock()
	defer p.mu.Unlock()
	status.Queued = len(p.queue)
	now := time.Now()
	for _, e := range p.entries {
		switch {
		case !e.finished:
			status.Pending++
		case !now.Before(e.expires):
		case e.success:
			status.Cached++
		default:
			status.Retry++
		}
	}
	return status
}
