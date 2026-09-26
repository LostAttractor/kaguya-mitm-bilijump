// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/daeuniverse/dae/component/plugin"
)

func Configure(spec plugin.Spec) (plugin.Factory, error) {
	conf, err := parseConfig(spec.Config)
	if err != nil {
		return nil, err
	}
	if err := conf.validate(); err != nil {
		return nil, err
	}
	return func(ctx context.Context, services plugin.Services) (plugin.Plugin, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if services.BodyMemory == nil {
			return nil, errors.New("body memory budget is required")
		}
		local := conf
		if local.CacheFile != "" && !filepath.IsAbs(local.CacheFile) {
			local.CacheFile = filepath.Join(services.BaseDir, local.CacheFile)
		}
		p := newPlugin(local, services.Logger, services.BodyMemory)
		if p.conf.CaptureCookie && p.conf.PersistCookie {
			p.cookies.storage = services.Storage
		}
		return p, nil
	}, nil
}
