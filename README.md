# seabird-irc-backend

## Configuration

The backend is configured with environment variables.

| Variable | Default | Description |
| --- | --- | --- |
| `IRC_HOST` | required | Server URL: `irc://`, `ircs://`, or `ircs+unsafe://` to skip certificate verification |
| `IRC_NICK` | required | Nick to use |
| `IRC_USER` | `IRC_NICK` | Username |
| `IRC_NAME` | `IRC_USER` | Real name |
| `IRC_PASS` | | Server password, sent with PASS |
| `IRC_SASL_USER` | `IRC_NICK` | Account to log in to with SASL PLAIN |
| `IRC_SASL_PASS` | | Password for SASL PLAIN. Setting it enables PLAIN |
| `IRC_TLS_CERT` | | Client certificate file. Without `IRC_SASL_PASS`, it's used to log in with SASL EXTERNAL |
| `IRC_TLS_KEY` | | Key file for `IRC_TLS_CERT` |
| `IRC_CHANNELS` | | Comma-separated channels to join |
| `IRC_COMMAND_PREFIX` | `!` | Prefix for bot commands |
| `IRC_ID` | `seabird` | ID of this backend in seabird-core |
| `IRC_DEBUG` | `false` | Log every line sent and received |
| `NICK_CHECK_DURATION` | `1m` | How often to try getting `IRC_NICK` back if it was taken |
| `SEABIRD_HOST` | required | seabird-core URL |
| `SEABIRD_TOKEN` | required | seabird-core token |

When SASL is configured, the backend won't connect unless the server
supports SASL and accepts the credentials.

## IRCv3 capabilities

The backend asks for these capabilities and carries on without any the
server doesn't offer:

| Capability | Used for |
| --- | --- |
| `batch` | Receiving and sending multiline messages, and labeled responses |
| `draft/multiline` | Sending multi-line messages as one message, and receiving them joined |
| `message-tags` | Message IDs and replies |
| `echo-message` | Learning the ID the server gave a message the backend sent |
| `labeled-response` | Matching the echo, or an error, to the message that caused it |
| `multi-prefix` | Seeing every prefix a channel member has |
| `sasl` | Logging in, when SASL is configured |

## Message IDs and replies

The backend advertises `BACKEND_FEATURE_REPLY` to seabird-core, and passes
IRC `msgid` tags as message IDs on incoming messages, commands, mentions
and actions, in channels and in private. IRC doesn't say who wrote the
message being replied to, so incoming replies have an ID but no author.

A reply is the `+reply` client tag, or `+draft/reply` from servers that
only know the draft name. Incoming messages are read from either, and
`+reply` wins if both are set.

To reply, the backend tags the first line of the message, or the `BATCH`
line of a multiline message, with both `+reply` and `+draft/reply`, since
servers drop client tags they don't know. A reply to a message the
conversation has no ID for, or to a server without `message-tags`, is sent
as an ordinary message. The backend adds no text of its own to tell the
reader what's being replied to.

With `message-tags`, `echo-message`, `labeled-response` and `batch`, every
line, or multiline batch, the backend sends gets a label. The server's
echo of it, which is the message from the backend's own nick, gives the
ID. The IDs are reported to seabird-core in the order the parts were sent,
and a part whose echo has no ID is left out. An error such as `404`
(cannot send to channel) or `401` (no such nick) fails the request with a
reason, while other replies, like a notice from the server, are neither an
ID nor a failure. Without those caps, a send is reported as successful
once the server has processed it, with no IDs.

If the server doesn't answer a send within 4 seconds, the message was
probably delivered, so the request is reported as successful without IDs
and a warning is logged. Failing it would invite a retry that sends the
message twice.

With `echo-message` the server echoes the backend's own messages back.
These are never passed on to seabird-core as events.
