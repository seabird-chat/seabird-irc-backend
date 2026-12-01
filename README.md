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
| `IRC_NICKSERV_PASS` | | Password to IDENTIFY to NickServ with after connecting |
| `IRC_CHANNELS` | | Comma-separated channels to join |
| `IRC_COMMAND_PREFIX` | `!` | Prefix for bot commands |
| `IRC_ID` | `seabird` | ID of this backend in seabird-core |
| `IRC_DEBUG` | `false` | Log every line sent and received |
| `NICK_CHECK_DURATION` | `1m` | How often to try getting `IRC_NICK` back if it was taken |
| `SEABIRD_HOST` | required | seabird-core URL |
| `SEABIRD_TOKEN` | required | seabird-core token |

When SASL is configured, the backend won't connect unless the server
supports SASL and accepts the credentials.
