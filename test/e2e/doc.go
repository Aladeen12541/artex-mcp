// Package e2e is the end-to-end suite of implementation plan §9.3 (E1–E9),
// plus the lease-expiry (silent agent), hygiene, container-hardening and
// setup-rollback checks of part D.
// It runs on the host against artex-lab (lab/README.md): artex-mcp's MCP port
// on 127.0.0.1:8795 and ARTEX's API on 127.0.0.1:8797, as the lab admin and
// agent tokens kept in lab/.env. Scripted agents (test/fakeagent) serve
// ARTEX's turns; the upstream is test/labupstream and the only target is
// lab/target, both inside the lab. Everything else runs inside the lab.
//
// The tests carry the build tag e2e, so `go test ./...` skips them:
//
//	lab/artex-lab.sh mcp-up      # artex-mcp, labupstream and labtarget running
//	make e2e                      # go test -tags e2e ./test/e2e/
//
// Secrets (the admin password, agent tokens, the canary) never reach test
// output: failures name ids, codes and lengths, not values.
package e2e
