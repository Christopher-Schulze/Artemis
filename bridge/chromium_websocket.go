package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Christopher-Schulze/Artemis/network"
)

// webSocketCheckQueue bounds the WebSockets of one page that wait for their check.
const webSocketCheckQueue = 32

// WebSocketStats counts the checked WebSockets of all pages of this browser.
func (b *ChromiumBrowser) WebSocketStats() network.WebSocketGuardStats {
	return b.webSockets.Stats()
}

// handleWebSocketEvent queues the policy check of a WebSocket that a page opened.
// CDP reports the connection and cannot hold it: behind the policy proxy the proxy
// refuses it, elsewhere the check closes the page. It returns false when an
// unchecked connection would stay open.
func (p *Page) handleWebSocketEvent(event CDPEvent, checks chan<- network.WebSocketEvent) bool {
	if event.Method != "Network.webSocketCreated" || !p.ownsPolicySession(event.SessionID) {
		return true
	}
	var payload struct {
		RequestID string `json:"requestId"`
		URL       string `json:"url"`
	}
	if err := json.Unmarshal(event.Params, &payload); err != nil {
		p.failNetworkEnforcement(fmt.Errorf("decode Network.webSocketCreated: %w", err))
		return false
	}
	select {
	case checks <- network.WebSocketEvent{RequestID: payload.RequestID, URL: payload.URL}:
		return true
	default:
		if p.owner.browser.behindProxy {
			return true
		}
		p.failNetworkEnforcement(fmt.Errorf("Network.webSocketCreated queue exhausted"))
		return false
	}
}

func (p *Page) runWebSocketChecks(ctx context.Context, checks <-chan network.WebSocketEvent) {
	browser := p.owner.browser
	for {
		select {
		case <-ctx.Done():
			return
		case event := <-checks:
			decision := browser.webSockets.EvaluateContext(ctx, event)
			if decision.Verdict == network.WebSocketVerdictAllow || decision.Unresolved || browser.behindProxy {
				continue
			}
			closeCtx, cancel := context.WithTimeout(ctx, policyRequestTimeout)
			err := browser.transport.Call(closeCtx, "Target.closeTarget", map[string]string{"targetId": p.TargetID()}, nil)
			cancel()
			// A protocol error means that the page is already gone.
			var gone *ProtocolError
			if err != nil && ctx.Err() == nil && !errors.As(err, &gone) && !IsCDPError(err, CDPErrorClosed) {
				p.failNetworkEnforcement(fmt.Errorf("close page after a forbidden WebSocket: %w", err))
			}
			return
		}
	}
}
