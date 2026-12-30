package deploy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
)

// PortalServer is a server of a Cloudflare MCP Portal. Cloudflare reads its tools only now and then. After a release of the
// server, this makes it read them at once.
type PortalServer struct {
	Account string `json:"account"`
	ID      string `json:"id"`
}

var serverID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func (*PortalServer) accepts() string { return "" }

func (p *PortalServer) deploy(ctx context.Context, e Environment, _ component) error {
	api, err := e.cloudflare(p.Account)
	if err != nil {
		return err
	}
	if !serverID.MatchString(p.ID) {
		return errors.New("invalid ID of the portal server")
	}
	// A server that has just been deployed can need a moment.
	for attempt := 0; ; attempt++ {
		err := api.call(ctx, http.MethodPost, "/access/ai-controls/mcp/servers/"+p.ID+"/sync", nil, nil)
		if err == nil {
			_, _ = fmt.Fprintf(e.Log, "%s is synced\n", p.ID)
			return nil
		}
		if attempt == 19 {
			return fmt.Errorf("%s is not synced: %w", p.ID, err)
		}
		if err := e.sleep(ctx, 10); err != nil {
			return err
		}
	}
}
