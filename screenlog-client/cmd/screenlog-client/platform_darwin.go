//go:build darwin

package main

import (
	"log"
	"time"

	"screenlog-client/internal/capture"
	"screenlog-client/internal/config"
	"screenlog-client/internal/contracts"
	"screenlog-client/internal/recorder"
)

func buildCaptureEngine(cfg config.Config, recRef **recorder.Recorder) (capture.Engine, error) {
	eng := capture.NewDarwinHelperEngine(capture.DarwinHelperConfig{
		HelperPath:        cfg.HelperPath,
		FPS:               cfg.CaptureFPS,
		DisplayID:         cfg.DisplayID,
		StagingDir:        cfg.StagingDir(),
		ExcludedApps:      cfg.ExcludedApps,
		ExcludedBundleIDs: cfg.ExcludedBundleIDs,
		OnPauseChange: func(reason contracts.PauseReason, active bool, ts time.Time) {
			if recRef != nil && *recRef != nil {
				(*recRef).NotifyPause(reason, active, ts)
			}
		},
		OnPermissionLost: func(reason string) {
			log.Printf("permission missing (%s): grant Screen Recording access in System Settings -> Privacy & Security -> Screen Recording", reason)
			if recRef != nil && *recRef != nil {
				(*recRef).SetPermissionMissing(true)
			}
		},
	})
	return eng, nil
}
