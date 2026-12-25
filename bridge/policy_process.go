package bridge

import (
	"context"
	"errors"

	"github.com/Christopher-Schulze/Artemis/network"
	browserprocess "github.com/Christopher-Schulze/Artemis/process"
	"github.com/Christopher-Schulze/Artemis/security"
)

// PolicyProcess is a Chromium process whose whole traffic, WebSockets and workers
// included, goes through a proxy that enforces the network policy. Closing it ends
// the process and then the proxy.
type PolicyProcess struct {
	*browserprocess.Browser
	proxy *chromiumPolicyProxy
}

// LaunchPolicyProcess starts Chromium behind the policy proxy for an owner that
// connects to it separately.
func LaunchPolicyProcess(ctx context.Context, config browserprocess.LaunchConfig) (*PolicyProcess, error) {
	policy, err := launchPolicy(config)
	if err != nil {
		return nil, err
	}
	return launchBehindPolicy(ctx, config, policy)
}

func launchBehindPolicy(ctx context.Context, config browserprocess.LaunchConfig, policy *network.Policy) (*PolicyProcess, error) {
	proxy, err := newChromiumPolicyProxy(ctx, policy)
	if err != nil {
		return nil, err
	}
	config.PolicyProxyURL = proxy.URL()
	process, err := browserprocess.Launch(ctx, config)
	if err != nil {
		return nil, errors.Join(err, proxy.Close())
	}
	return &PolicyProcess{Browser: process, proxy: proxy}, nil
}

// Connect opens a CDP connection whose pages enforce config. The process keeps its
// own owner.
func (p *PolicyProcess) Connect(ctx context.Context, config network.PolicyConfig) (*ChromiumBrowser, error) {
	policy, err := network.NewPolicy(config, nil, nil)
	if err != nil {
		return nil, err
	}
	policy.SetRequestFilter(security.NewAdBlocker())
	browser, err := connectChromium(ctx, p.Endpoint(), nil, policy, nil)
	if err != nil {
		return nil, err
	}
	browser.behindProxy = true
	return browser, nil
}

// Close stops the process and then its proxy.
func (p *PolicyProcess) Close() error {
	return errors.Join(p.Browser.Close(), p.proxy.Close())
}
