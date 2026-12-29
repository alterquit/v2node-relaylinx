package panel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wyx2685/v2node/conf"
)

func TestGetUserAliveSlowPanel(t *testing.T) {
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stop }))
	defer srv.Close()
	defer close(stop)
	none := 0
	c, err := New(&conf.NodeConfig{APIHost: srv.URL, NodeID: 1, Key: "s3cr3t-token", Timeout: 1, RetryCount: &none})
	if err != nil {
		t.Fatal(err)
	}
	// The client's own timeout: nobody is limited until the panel answers.
	if alive, err := c.GetUserAlive(context.Background()); err != nil || alive == nil {
		t.Fatalf("a slow panel must fail open; got %v %v", alive, err != nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.GetUserAlive(ctx); err == nil || strings.Contains(err.Error(), "s3cr3t-token") {
		t.Fatal("want an error that does not hold the node token")
	}
}
