# Changelog

Notable changes to the plugin. Versions follow [Semantic Versioning](https://semver.org).

## 0.1.0 (not yet released)

First release. Requires Mattermost 11.7.0 or later.

### Two-way SMS

- An inbound SMS to a DIDWW number appears as a thread in the channel the number is mapped to; a reply in the thread goes back by SMS, and a reaction confirms that DIDWW accepted it.
- `/didww sms` starts a conversation from a number mapped to the current channel.
- Posts outside SMS threads in a mapped channel stay in Mattermost, and their author is told so privately.
- SMS from a sender name instead of a number get a thread of their own, marked as not open to replies.
- SMS text is shown as written: it can't mention people or render Markdown, and web addresses stay clickable.
- Redelivered SMS are posted once. An SMS that failed to post is taken again when DIDWW retries it.
- An outbound SMS is never retried once DIDWW may have received it, so a recipient can't get it twice.
- Files attached to a reply aren't sent, and the author is told so.

### Call notifications

- An inbound call to a mapped number posts one message that follows the call as it rings, connects and ends, or shows a missed call.
- Voice IN Call Events and CDR streaming are both supported.

### Account management

- `/didww` shows the balance, numbers and Voice IN trunks, searches coverage, buys a number after a button confirmation that shows its area and prices, and routes numbers to trunks. These commands are for system admins and are written to the audit log.
- `/didww map`, `unmap` and `mappings` connect numbers to channels; `/didww webhook-urls` prints what to configure in DIDWW.

### Operations

- Webhooks are authenticated with a generated secret sent in a header, and rejected calls are logged without message text.
- Safe on a multi-node cluster: creating a conversation thread and changing number mappings take cluster-wide locks.
