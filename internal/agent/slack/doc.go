//go:build agent

// Package slack is the Slack channel of the built-in agent: it receives
// direct messages and mentions over Socket Mode and answers through the Web
// API, implementing agentapi.Channel.
//
// Socket Mode means the server only reaches out: it opens a WebSocket to
// Slack with an app-level token and needs no public URL, request signing or
// inbound port. Everything else (posting, editing, uploading charts) is a
// plain HTTPS call to the Web API with the bot token.
//
// # Slack app configuration
//
// Create an app at https://api.slack.com/apps (from scratch) in the
// workspace, then:
//
//   - Socket Mode: on. This asks for an app-level token with the
//     connections:write scope; it starts with xapp- and is Config.AppToken.
//   - OAuth & Permissions, bot token scopes: app_mentions:read, chat:write,
//     im:history, files:write. Install the app to the workspace; the Bot
//     User OAuth Token starts with xoxb- and is Config.BotToken.
//   - Event Subscriptions: on, subscribe to the bot events message.im and
//     app_mention (with Socket Mode no request URL is needed).
//   - Interactivity & Shortcuts: on (again no request URL with Socket Mode);
//     the Approve and Reject buttons of document proposals need it. A press
//     by someone who may not decide is answered to them alone with
//     chat.postEphemeral, which chat:write already covers.
//   - App Home: enable the Messages tab and allow users to send messages
//     from it, or people cannot write to the bot directly.
//
// Mentions work in the channels the bot was invited to (/invite @app). The
// answer to a mention goes to the thread of the question; in a direct
// message it goes to the conversation, or to the thread the person wrote in.
//
// # What the package does not do
//
// It does not decide who may talk to the agent: every sender's message is
// handed to the agentapi.Handler with the Slack user id (U… or W…), and the
// handler maps it to an identity or refuses it. Tokens never appear in logs
// or errors: they travel only in the Authorization header.
package slack
