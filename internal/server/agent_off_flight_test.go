//go:build !agent && duckdb_arrow

package server

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
)

// Flight SQL, the other listener: without the agent build tag an agent
// token is an invalid credential there too.
func TestFlightAgentTokenWithoutAgentBuild(t *testing.T) {
	addr, _ := startFlight(t)
	cl := flightClient(t, addr)
	ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+forgedAgentToken)
	_, err := cl.Execute(ctx, "SELECT 1")
	wantCode(t, err, codes.Unauthenticated)
}
