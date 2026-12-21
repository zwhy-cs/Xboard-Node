package controlplane

import (
	"context"
	"fmt"

	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/cedar2025/xboard-node/internal/panel"
)

// MachinePanelControlPlane implements ControlPlane for a single node running
// under the machine orchestrator.
type MachinePanelControlPlane struct {
	client     *panel.Client
	push       PushClient
	registerFn func(statuses chan<- StatusChange) *NodeMailbox
}

func NewMachinePanelControlPlane(
	client *panel.Client,
	push PushClient,
	registerFn func(statuses chan<- StatusChange) *NodeMailbox,
) *MachinePanelControlPlane {
	return &MachinePanelControlPlane{
		client:     client,
		push:       push,
		registerFn: registerFn,
	}
}

func (p *MachinePanelControlPlane) SupportsDiscovery() bool { return false }

func (p *MachinePanelControlPlane) Initial(
	ctx context.Context,
	_ func() map[string]interface{},
	_ chan<- Event,
	statuses chan<- StatusChange,
) (Bootstrap, error) {
	bootstrap := Bootstrap{Revoked: p.client.Revoked()}

	configSnapshot, err := p.client.GetConfig()
	if err != nil {
		return Bootstrap{}, fmt.Errorf("machine initial config: %w", err)
	}
	if configSnapshot == nil {
		return Bootstrap{}, fmt.Errorf("machine initial config is nil")
	}
	users, err := p.client.GetUsers()
	if err != nil {
		p.client.ResetConfigETag()
		return Bootstrap{}, fmt.Errorf("machine initial users: %w", err)
	}
	if configSnapshot.BaseConfig.PushInterval > 0 {
		bootstrap.PushInterval = configSnapshot.BaseConfig.PushInterval
	}
	if configSnapshot.BaseConfig.PullInterval > 0 {
		bootstrap.PullInterval = configSnapshot.BaseConfig.PullInterval
	}
	bootstrap.Config, err = model.NodeSpecFromPanelValidated(configSnapshot)
	if err != nil {
		p.client.ResetETags()
		return Bootstrap{}, fmt.Errorf("machine initial config normalize: %w", err)
	}
	bootstrap.Users = model.UserSpecsFromPanel(users)

	if p.push != nil {
		if p.registerFn != nil {
			bootstrap.Mailbox = p.registerFn(statuses)
		}
		bootstrap.Push = p.push
	}
	return bootstrap, nil
}

func (p *MachinePanelControlPlane) Poll(ctx context.Context) (Snapshot, error) {
	return pollPanelClient(ctx, p.client, "machine poll")
}

func (p *MachinePanelControlPlane) Discover(
	_ context.Context,
	_ func() map[string]interface{},
	_ chan<- Event,
	_ chan<- StatusChange,
) (PushClient, error) {
	return nil, nil
}

func (p *MachinePanelControlPlane) Report(payload ReportPayload) error {
	return p.client.Report(
		payload.Traffic, payload.Alive, payload.Online,
		payload.CPU, payload.Mem, payload.Swap, payload.Disk,
		payload.Metrics,
	)
}

func (p *MachinePanelControlPlane) ReportDevices(push PushClient, devices map[int][]string) {
	if push != nil {
		push.SendDeviceReport(devices)
	}
}

func (p *MachinePanelControlPlane) Metrics() APIMetrics {
	api := p.client.SnapshotMetrics()
	return APIMetrics{Success: api.Success, Failure: api.Failure}
}

func (p *MachinePanelControlPlane) ResetETags() {
	p.client.ResetETags()
}
