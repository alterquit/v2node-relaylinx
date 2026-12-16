package panel

import (
	"context"

	"github.com/go-resty/resty/v2"
)

// Relaylinx node API v3 (docs/node-api-v3.md in relaylinx-panel). The read
// routes answer with the v1/v2 bodies byte for byte; traffic and online
// reports have their own bodies.
const (
	pathV3Config    = "/api/v3/node/config"
	pathV3Users     = "/api/v3/node/users"
	pathV3AliveList = "/api/v3/node/alivelist"
	pathV3Alive     = "/api/v3/node/alive"
	pathV3Traffic   = "/api/v3/node/traffic"
)

// v3req starts a v3 request. The node token goes in the Authorization
// header, never in the URL (the panel refuses ?token= on v3 with 400).
func (c *Client) v3req(ctx context.Context) *resty.Request {
	return c.v3client.R().SetContext(ctx).SetHeader("Authorization", "Bearer "+c.Token)
}

// request starts a request on the v3 or the v1/v2 API.
func (c *Client) request(ctx context.Context, v3 bool) *resty.Request {
	if v3 {
		return c.v3req(ctx)
	}
	return c.client.R().SetContext(ctx)
}
