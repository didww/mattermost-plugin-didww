# Security policy

## Supported versions

Security fixes go into the latest release. Please upgrade before reporting a problem you see in an older one.

## Reporting a vulnerability

Please don't open a public issue for a security problem.

Report it privately through GitHub: on the repository's **Security** tab, choose **Report a vulnerability** ([direct link](https://github.com/didww/mattermost-plugin-didww/security/advisories/new)). Only the maintainers can see the report.

Include what you can of:

- the plugin version and the Mattermost server version;
- what an attacker can do, and what access they need (none, a channel member, a system admin);
- steps to reproduce it, or a proof of concept.

Leave out real credentials, webhook secrets, phone numbers and message text. Placeholders are enough.

## What is in scope

The plugin handles DIDWW credentials, accepts webhooks from the internet and posts text written by people outside Mattermost, so these matter most:

- calling the webhook routes without the webhook secret, or learning the secret;
- reading or changing DIDWW account data, or sending SMS, without the permission the plugin requires;
- SMS or call data that makes a post do more than show text, or notifies people it shouldn't;
- credentials, secrets or message text ending up in logs or in replies to users.

Problems in Mattermost itself belong to [Mattermost's security process](https://mattermost.com/security-vulnerability-report/), and problems in DIDWW's services to DIDWW.
