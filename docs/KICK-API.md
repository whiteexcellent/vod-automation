# Kick API contract

Checked 2026-12-10 against the official documentation.

Studio polls registered channel slugs with an app access token and repeated `slug` parameters on `GET /public/v1/channels`. Each request supports up to 50 slugs of up to 25 characters. The response carries an integer broadcaster ID and stream state. Only an explicit `is_live: false` records an offline observation. Missing rows and missing flags leave the previous state untouched. [Channel API](https://docs.kick.com/apis/channels.md)

Kick deprecated `GET /public/v1/livestreams` on 2026-06-23. Its replacements serve active streams through cursor pagination on `/public/v2/livestreams` or a known set of user IDs on `/public/v1/users/livestreams`. Slug-based channel polling continues to use the documented channels endpoint. [Livestream APIs](https://docs.kick.com/apis/livestreams.md) · [Kick changelog](https://github.com/KickEngineering/KickDevDocs/blob/main/changelog.md)

The published API index contains no completed-VOD listing or download contract. The chat reference documents sending and deleting messages. Signed chat webhooks supply new deliveries. For past content, Studio accepts authorized media and chat imports. [API index](https://docs.kick.com/llms.txt) · [Chat](https://docs.kick.com/apis/chat.md) · [Webhook events](https://docs.kick.com/events/event-types.md)
