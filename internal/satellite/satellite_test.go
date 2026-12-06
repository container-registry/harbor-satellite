package satellite

import (
	"context"
	"testing"
	"time"

	"github.com/container-registry/harbor-satellite/internal/satellite/events"
	"github.com/container-registry/harbor-satellite/internal/shared/logger"
	"github.com/container-registry/harbor-satellite/pkg/config"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestSatellite_RegisterEventsAndStop(t *testing.T) {
	log := zerolog.Nop()
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), logger.LoggerKey, &log))
	defer cancel()

	cm, err := config.NewConfigManager("", "", "", "", false, &config.Config{})
	require.NoError(t, err)

	es := events.NewEventScheduler(&log)
	sat := NewSatellite(cm, nil, "", "", "", es)

	require.NoError(t, sat.registerEvents(ctx, cm))

	cancel()
	stopCtx, stopCancel := context.WithTimeout(context.WithValue(context.Background(), logger.LoggerKey, &log), 2*time.Second)
	defer stopCancel()
	sat.Stop(stopCtx)
}
