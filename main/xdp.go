package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/xtls/xray-core/app/xdp"
	"github.com/xtls/xray-core/common/errors"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf/serial"
)

// startXDP reads the optional top-level "xdp" block from the merged text
// config. It returns (nil, nil) when the feature is disabled, unavailable, or
// failed to attach in the default fail-open mode. With xdp.strict=true an
// attach/validation error is returned so executeRun can abort startup.
func startXDP() (io.Closer, error) {
	files := getConfigFilePath(false)
	if len(files) == 0 {
		return nil, nil
	}
	if len(files) == 1 && files[0] == "stdin:" {
		// stdin has already been consumed by startXray; the optional kernel
		// extension needs a file-based config to be re-read here.
		return nil, nil
	}

	merged, err := core.GetMergedConfig(files)
	if err != nil {
		errors.LogWarning(context.Background(), "xdp: failed to re-read config for xdp block: ", err)
		return nil, nil
	}
	if strings.TrimSpace(merged) == "" {
		return nil, nil
	}
	jc, err := serial.DecodeJSONConfig(strings.NewReader(merged))
	if err != nil {
		errors.LogWarning(context.Background(), "xdp: failed to decode xdp config: ", err)
		return nil, nil
	}
	cfg := jc.XDP
	if cfg == nil || !cfg.Enabled {
		return nil, nil
	}
	if len(cfg.AllowedPorts) == 0 {
		cfg.AllowedPorts = jc.InboundPorts()
	}

	fail := func(err error) (io.Closer, error) {
		if cfg.Strict {
			return nil, err
		}
		errors.LogWarning(context.Background(), "xdp: kernel defense not attached (continuing without XDP): ", err)
		return nil, nil
	}
	if err := cfg.Validate(); err != nil {
		return fail(err)
	}
	h, err := xdp.Attach(cfg)
	if err != nil {
		return fail(err)
	}
	errors.LogInfo(context.Background(), "xdp: kernel defense attached on ", fmt.Sprint(cfg.Interfaces))
	return h, nil
}
