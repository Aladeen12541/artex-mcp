// Package headercheck is the in-process half of the Phase 0 header check
// (implementation plan §8, Phase 0 item 6): it builds ARTEX's own LLM provider
// with agent.Config.NewProvider for a profile that names the session header
// X-Artex-Session, sends requests carrying ARTEX's session ids for the goals,
// planner, worker, main-agent and compactor roles to an httptest server, and
// checks that each request arrives with the header and that artex-mcp's
// session parser (internal/session) reads the same role and ids from it.
//
// It is a separate module because it compiles against ARTEX itself
// (github.com/Autumn-27/artex, replaced by the local checkout) and ARTEX's Norma
// fork; the artex-mcp module never depends on ARTEX. `make headercheck` runs it;
// `make compat` runs it against a temporary clone of ARTEX main.
//
// No request content is stored: the test server keeps only the header value,
// the path, the model name and whether a bearer key was sent.
package headercheck
