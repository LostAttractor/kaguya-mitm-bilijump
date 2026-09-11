// SPDX-License-Identifier: AGPL-3.0-only

package bilijump

import (
	"context"
	"path/filepath"

	"github.com/daeuniverse/dae/component/plugin"
)

func Validate(spec plugin.Spec) error {
	conf, err := parseConfig(spec.Config)
	if err != nil {
		return err
	}
	return conf.validate()
}

// Setup prepares one isolated instance. Workers start only after host activation.
func Setup(ctx context.Context, spec plugin.Spec, services plugin.Services) (plugin.Plugin, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conf, err := parseConfig(spec.Config)
	if err != nil {
		return nil, err
	}
	if conf.CacheFile != "" && !filepath.IsAbs(conf.CacheFile) {
		conf.CacheFile = filepath.Join(services.BaseDir, conf.CacheFile)
	}
	return newPlugin(conf, services.Logger)
}
