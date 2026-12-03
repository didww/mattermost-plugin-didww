# Mattermost DIDWW plugin

Connects Mattermost to a [DIDWW](https://www.didww.com) account:

- **Two-way SMS.** Inbound SMS to a DIDWW number appear as a thread in the channel the number is mapped to. Replies in that thread are sent back by SMS (a ✅ reaction confirms delivery to DIDWW). `/didww sms` starts a new conversation. Other posts in that channel stay in Mattermost, and their author gets a private note saying so.
- **Call notifications.** Inbound calls to a mapped number post one message that updates as the call rings, connects and ends, or shows a missed call.
- **Account management.** `/didww` shows the balance and numbers, searches coverage, buys numbers after confirmation and routes numbers to Voice IN trunks.

Mattermost has no SIP stack, so calls aren't answered in Mattermost; the plugin only reports them.

## Install

Download the bundle from the [releases page](https://github.com/didww/mattermost-plugin-didww/releases), or build it:

```bash
make dist   # builds dist/com.didww.mattermost-plugin-didww-<version>.tar.gz
```

Upload the bundle in **System Console → Plugins → Plugin Management**, or run `make deploy` with `MM_SERVICESETTINGS_SITEURL` and `MM_ADMIN_TOKEN` set. Requires Mattermost 11.7.0 or later.

## Configure

In **System Console → Plugins → DIDWW**:

| Setting | Purpose |
|---|---|
| DIDWW API key / environment | API v3 key for `/didww` account commands (production or sandbox). |
| SMS OUT endpoint, username, password | Credentials of a DIDWW **SMS HTTP OUT** trunk, used to send replies. Whitelist the Mattermost server's public IP on that trunk. The endpoint must be `https://sms-out.didww.com` or a regional `https://*.sms-out.didww.com`; with any other value SMS aren't sent, the sender is told why, and the server log has a warning. |
| Webhook secret | Click **Regenerate**. DIDWW must send it in an `X-Webhook-Secret` header; webhooks are rejected while it's empty. |

Then map numbers to channels: `/didww map +12125551234 ~support`.

### DIDWW side

`/didww webhook-urls` prints these with your server's URL filled in. `<site>` is your Mattermost Site URL, which DIDWW must be able to reach over HTTPS.

1. **SMS HTTP IN trunk** (DIDWW portal → SMS trunks): HTTP method `POST`, body type `JSON`, Request URL `<site>/plugins/com.didww.mattermost-plugin-didww/webhook/sms`, header `X-Webhook-Secret: <secret>`, body:
   ```json
   {"SMS_UUID":"{SMS_UUID}","SMS_SRC_ADDR":"{SMS_SRC_ADDR}","SMS_DST_ADDR":"{SMS_DST_ADDR}","SMS_TEXT_BASE64_ENCODED":"{SMS_TEXT_BASE64_ENCODED}"}
   ```
   Assign your numbers to this trunk. URL-encoded, multipart and query-parameter formats work too, as long as they use the `SMS_*` names.
2. **SMS HTTP OUT trunk**: whitelist the server IP and copy its credentials into the plugin settings.
3. **Voice IN Call Events** (DIDWW support enables them on request): endpoint `<site>/plugins/com.didww.mattermost-plugin-didww/webhook/call-events`, header `X-Webhook-Secret: <secret>`. GZIP compression may be on.
   Alternatively, point **Voice IN CDR streaming** at `.../webhook/cdr` for one summary per finished call. Use one or the other, or calls are reported twice.

## Commands

| Command | Who |
|---|---|
| `/didww sms <from-did> <to-number> <message>` | Members of the channel the number is mapped to |
| `/didww map <did> [~channel]`, `unmap <did>`, `mappings` | System admins |
| `/didww balance`, `numbers [digits]`, `trunks` | System admins |
| `/didww coverage <country-iso> [area]`, `buy <sku-id>` | System admins (purchases need a button confirmation) |
| `/didww route <did> <trunk-id>` | System admins |
| `/didww webhook-urls` | System admins |

## How it behaves

- **Who can text.** Any member of a mapped channel can reply by SMS from that channel's number. Map a number only to channels whose members should be able to send from it.
- **Redeliveries.** DIDWW retries an SMS for an hour after an error response. Each `SMS_UUID` is processed once, and a delivery that failed to post is processed again on retry. Re-sent CDRs are skipped too.
- **Sender names.** An SMS from a sender name instead of a number (for example a bank's alert) gets a thread of its own. Such senders can't receive SMS, so replies in that thread aren't sent, and their author gets a private note saying so.
- **Files.** An SMS can't carry files. The text of a reply with attachments is sent without them, a reply with only attachments isn't sent, and the author gets a private note either way.
- **Unmapped numbers.** SMS and calls to numbers without a mapping are acknowledged and dropped, with a warning in the server log.
- **Rejected webhooks.** A webhook call with a missing or wrong secret, or a malformed SMS or call event, is refused with a warning in the server log (at most one a minute for a wrong secret). The log never includes the message text.
- **Formatting in SMS.** SMS text is shown as it was written. Markdown in it isn't rendered, so an SMS can't post an image, a link that hides its target, a heading or anything else that looks like more than a text message. Web addresses stay clickable and show where they lead.
- **Mentions in SMS.** Text from SMS can't trigger mentions: `@` is followed by a zero-width space, so `@channel` in an SMS doesn't notify anyone.
- **Message length.** Outbound messages are limited to 1,600 characters. DIDWW's 10 requests/second limit is handled with retries.
- **Clusters.** The plugin runs on every node of a cluster. Creating an SMS conversation thread and changing number mappings take cluster-wide locks, so two nodes can't start duplicate threads or overwrite each other's mappings. Events for a single call are serialized per node; DIDWW delivers them in order, so cross-node races are unlikely.

## Development

```bash
SKIP_DOCKER_TESTS=1 go test ./server/...
./bin/golangci-lint run ./...   # after `make install-go-tools`
```

To deploy to a remote Docker host running the official `mattermost/docker` setup, set `DEPLOY_HOST` (and optionally `DEPLOY_SSH_KEY`) in a gitignored `.deploy.env` and run `./build/deploy-remote.sh`. It copies the working tree, including uncommitted changes, runs lint and unit tests in a `golang` container there, and only if they pass builds the plugin and installs it with `mmctl`; nothing is built locally. `./build/deploy-remote.sh check` runs only the lint and tests. Other settings are described at the top of the script.

To test SMS replies locally without DIDWW, enable developer mode (`ServiceSettings.EnableDeveloper`). The SMS OUT endpoint may then be any URL, for example a local mock server.

Code layout (`server/`):

| Package | Contents |
|---|---|
| `didww/` | DIDWW API v3 (via the official Go SDK) and SMS OUT clients |
| `sms/` | Conversation threads and replies |
| `calls/` | Call notifications |
| `command/` | `/didww` |
| `api/` | Webhooks and the purchase button |
| `store/kvstore/` | Plugin KV records |

## Contributing

Bug reports and pull requests are welcome; see [CONTRIBUTING.md](CONTRIBUTING.md). Changes are listed in [CHANGELOG.md](CHANGELOG.md).

## Security

Please report vulnerabilities privately, as described in [SECURITY.md](SECURITY.md), not in a public issue.

## License

[Apache License 2.0](LICENSE).
