package bridge

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Christopher-Schulze/Artemis/network"
	browserprocess "github.com/Christopher-Schulze/Artemis/process"
	"github.com/coder/websocket"
)

// webSocketSite serves a page that opens a WebSocket itself and from a worker, and
// writes both results into its title.
func webSocketSite(t *testing.T) (pageURL string, socketURL string, hits *atomic.Int64) {
	hits = new(atomic.Int64)
	socket := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		connection, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		_ = connection.Close(websocket.StatusNormalClosure, "")
	}))
	t.Cleanup(socket.Close)
	socketURL = strings.Replace(socket.URL, "http://", "ws://", 1)
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprintf(w, `<!doctype html><title>waiting</title><script>
const probe = 'const s = new WebSocket("%s"); s.onopen = () => done("open"); s.onerror = () => done("refused");';
const results = {};
const finish = (name, value) => { results[name] ??= value; if (results.page && results.worker) document.title = results.page + " " + results.worker; };
new Function("done", probe)((value) => finish("page", value));
new Worker(URL.createObjectURL(new Blob(["const done = (value) => postMessage(value);" + probe]))).onmessage = (event) => finish("worker", event.data);
</script>`, socketURL)
	}))
	t.Cleanup(page.Close)
	return page.URL, socketURL, hits
}

// WebRTC speaks UDP, which no HTTP proxy carries, so it must stay silent.
func TestWebRTCSendsNothingAroundThePolicyProxy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stun, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	packets := make(chan struct{}, 64)
	go func() {
		defer close(packets)
		buffer := make([]byte, 1500)
		for {
			if _, _, err := stun.ReadFrom(buffer); err != nil {
				return
			}
			packets <- struct{}{}
		}
	}()
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprintf(w, `<!doctype html><title>waiting</title><script>
const peer = new RTCPeerConnection({iceServers: [{urls: "stun:%s"}]});
peer.createDataChannel("probe");
peer.onicegatheringstatechange = () => { if (peer.iceGatheringState === "complete") document.title = "gathered"; };
peer.createOffer().then((offer) => peer.setLocalDescription(offer));
</script>`, stun.LocalAddr())
	}))
	t.Cleanup(page.Close)
	owner := openInPolicyProcess(t, ctx, network.PolicyConfig{AllowPrivateNetworks: true, AllowedPorts: []int{testURLPort(t, page.URL)}})
	target, err := owner.NewPage(ctx, page.URL)
	if err != nil {
		t.Fatal(err)
	}
	waitForDocumentTitle(t, ctx, target, "gathered")
	if err := stun.Close(); err != nil {
		t.Fatal(err)
	}
	if _, sent := <-packets; sent {
		t.Fatal("WebRTC reached a server around the proxy")
	}
}

func openInPolicyProcess(t *testing.T, ctx context.Context, policy network.PolicyConfig) *BrowserContext {
	t.Helper()
	process, err := LaunchPolicyProcess(context.Background(), browserprocess.LaunchConfig{BinaryPath: requireChromium(t).Path, Headless: true, StartupTimeout: 10 * time.Second, NetworkPolicy: &policy})
	if err != nil {
		t.Fatal(err)
	}
	browser, err := process.Connect(ctx, policy)
	if err != nil {
		t.Fatal(err, process.Close())
	}
	t.Cleanup(func() {
		if err := browser.Close(); err != nil {
			t.Error(err)
		}
		if err := process.Close(); err != nil {
			t.Error(err)
		}
		if _, err := http.Get(process.proxy.URL()); err == nil {
			t.Error("the proxy outlived its process")
		}
	})
	owner, err := browser.NewContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return owner
}

func TestWebSocketsOfPagesAndWorkersCannotBypassThePolicy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	pageURL, socketURL, hits := webSocketSite(t)
	pagePort, socketPort := testURLPort(t, pageURL), testURLPort(t, socketURL)

	denied := openInPolicyProcess(t, ctx, network.PolicyConfig{AllowPrivateNetworks: true, AllowedPorts: []int{pagePort}})
	page, err := denied.NewPage(ctx, pageURL)
	if err != nil {
		t.Fatal(err)
	}
	waitForDocumentTitle(t, ctx, page, "refused refused")
	if stats := denied.browser.WebSocketStats(); hits.Load() != 0 || stats.Blocked != 1 {
		t.Fatalf("a forbidden WebSocket got through %d times, %+v", hits.Load(), stats)
	}

	allowed := openInPolicyProcess(t, ctx, network.PolicyConfig{AllowPrivateNetworks: true, AllowedPorts: []int{pagePort, socketPort}})
	if page, err = allowed.NewPage(ctx, pageURL); err != nil {
		t.Fatal(err)
	}
	waitForDocumentTitle(t, ctx, page, "open open")
	if stats := allowed.browser.WebSocketStats(); stats.Allowed != 1 || stats.Blocked != 0 {
		t.Fatalf("allowed WebSocket: %+v", stats)
	}
}

// A browser that Artemis did not start has no policy proxy. There a forbidden
// WebSocket cannot be prevented, so its page is closed.
func TestAForbiddenWebSocketClosesThePageOfAnExternalBrowser(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pageURL, _, _ := webSocketSite(t)
	process, err := browserprocess.Launch(context.Background(), browserprocess.LaunchConfig{BinaryPath: requireChromium(t).Path, Headless: true, StartupTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := process.Close(); err != nil {
			t.Error(err)
		}
	})
	browser, err := ConnectChromiumWithPolicy(ctx, process.Endpoint(), network.PolicyConfig{AllowPrivateNetworks: true, AllowedPorts: []int{testURLPort(t, pageURL)}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := browser.Close(); err != nil {
			t.Error(err)
		}
	})
	owner, err := browser.NewContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	page, err := owner.NewPage(ctx, "about:blank")
	if err != nil {
		t.Fatal(err)
	}
	// The navigation itself may already fail with the closed page.
	_, _, _ = page.Navigate(ctx, pageURL)
	for page.State() != TargetStateClosed && page.State() != TargetStateDetached {
		if ctx.Err() != nil {
			t.Fatalf("the page is still %s", page.State())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := owner.NewPage(ctx, "about:blank"); err != nil {
		t.Fatalf("the browser is unusable afterwards: %v", err)
	}
}
