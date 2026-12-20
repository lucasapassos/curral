//go:build !agent

package auth

// agentFields is empty in a build without the agent tag: a Principal
// carries no field of the built-in chat agent, and costs nothing for it
// (a zero-size field that is not the struct's last takes no room).
type agentFields struct{}
