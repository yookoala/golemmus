package agent_test

import (
	"context"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/provider"
)

type externalTurnMonitor struct{}

func (externalTurnMonitor) Monitor(context.Context, <-chan struct{}, *agent.InferenceActivity, *provider.ProviderConfig, func(*agent.Event)) {
}

var _ agent.TurnMonitor = externalTurnMonitor{}
