package mcpserver

import (
	"context"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"artex-mcp/internal/config"
)

// ToolNames returns the names of the tools a server built with cfg registers,
// as an MCP client lists them. Tools gated by cfg (artex_sql, artex_transcript)
// appear only when cfg enables them. It registers the tools on a throwaway
// in-memory server and connects no dependency, so it is safe in tests and
// documentation checks (the shipped skill is checked against it).
func ToolNames(ctx context.Context, cfg *config.Config) ([]string, error) {
	if cfg == nil {
		return nil, errors.New("mcpserver: a config is required")
	}
	s := &Server{cfg: cfg}
	srv := mcp.NewServer(&mcp.Implementation{Name: "artex-mcp"}, nil)
	s.registerTools(srv)

	serverT, clientT := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, serverT, nil)
	if err != nil {
		return nil, err
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "artex-mcp-toolnames"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		return nil, err
	}
	defer cs.Close()

	var names []string
	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil {
			return nil, err
		}
		names = append(names, tool.Name)
	}
	return names, nil
}
