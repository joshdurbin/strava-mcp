package cmd

import (
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/server"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type noQueries struct{ server.Querier }

// The HTTP server must answer MCP over streamable HTTP at /mcp (what the
// cluster gateway federates): initialize, then list the registered tools.
func TestRunHTTPServer_StreamableMCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runHTTPServer(ctx, server.New(noQueries{}).MCPServer(), port, 0) }()

	url := "http://127.0.0.1:" + strconv.Itoa(port) + "/mcp"
	var session *mcp.ClientSession
	deadline := time.Now().Add(5 * time.Second)
	for {
		cctx, ccancel := context.WithTimeout(ctx, time.Second)
		session, err = mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).
			Connect(cctx, &mcp.StreamableClientTransport{Endpoint: url}, nil)
		ccancel()
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("connecting to %s: %v", url, err)
	}
	defer session.Close()

	tools, err := session.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) == 0 {
		t.Fatalf("tools=%v err=%v", tools, err)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("server did not shut down")
	}
}
