package panel

import "context"

// API is what a node controller needs from the panel. *Client implements it
// for both node APIs (v1/v2 and v3) and picks one according to ApiVersion, so
// the controller does not care which one is active.
type API interface {
	// GetNodeInfo returns the node's config, or nil, nil when it has not
	// changed since the last call.
	GetNodeInfo(ctx context.Context) (*NodeInfo, error)
	// ForgetNodeInfo makes the next GetNodeInfo report the config as new.
	ForgetNodeInfo()
	// GetUserList returns the node's users, or nil, nil when unchanged. An
	// empty, non-nil list means the panel removed every user.
	GetUserList(ctx context.Context) ([]UserInfo, error)
	// GetUserAlive returns the online device count per user (fails open).
	GetUserAlive(ctx context.Context) (map[int]int, error)
	// ReportUserTraffic hands traffic drained from the counters to the
	// panel. On error, Undelivered says which part must go back into the
	// counters.
	ReportUserTraffic(ctx context.Context, traffic []UserTraffic) error
	// RetryPendingTraffic resends traffic reports that are still waiting in
	// the v3 spool. A node that never used v3 has none and sends nothing.
	RetryPendingTraffic(ctx context.Context)
	// ReportNodeOnlineUsers reports the IPs each user is online from.
	ReportNodeOnlineUsers(ctx context.Context, data *map[int][]string) error
}

var _ API = (*Client)(nil)
