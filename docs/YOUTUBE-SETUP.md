# YouTube setup — first-time guide

VOD Automation Studio uses your own Google Cloud project and YouTube channel. No shared Google credentials are bundled. The current development candidate is for local testing; real provider access, uploads and public distribution remain HOLD until explicitly authorized and validated. These are instructions for an authorized future setup, not evidence that live Google operations have been tested.

## 1. Create your Google Cloud project

1. Sign in to [Google Cloud Console](https://console.cloud.google.com/) with your own Google account. Use the project selector to create a new project (for example, `VOD Studio Local`). Select that project for all remaining steps.
2. Open **APIs & Services > Library**, search for **YouTube Data API v3**, and select **Enable**. An API key alone cannot upload to a YouTube account; the desktop OAuth client below is required.
3. Open **Google Auth platform > Branding** (older consoles may call this the OAuth consent screen). Choose an app name, your support email and developer contact email. Review Google's policies and complete the required information.
4. Under **Audience**, choose **External** for a personal Google account; **Internal** is only appropriate for an eligible organization and its own users. For personal development, keep the external app in Testing and add the Google account that owns the intended YouTube channel under **Test users**. Add only authorized users.
5. Under **Data Access**, configure the scope `https://www.googleapis.com/auth/youtube` as required by the console. Studio needs this management scope for uploads, owned-video/playlist operations and metadata/thumbnail edits. Review the requested access; do not approve permissions you do not intend to grant. Testing-mode external OAuth refresh tokens with this scope expire after seven days; reconnect when needed. Broader distribution may require Google verification and compliance review; do not publish an OAuth app just to bypass testing restrictions.

Google reference: [Configure OAuth consent](https://developers.google.com/workspace/guides/configure-oauth-consent) and [refresh token expiration](https://developers.google.com/identity/protocols/oauth2#expiration).

## 2. Create a Desktop OAuth client

In **Google Auth platform > Clients** (or **APIs & Services > Credentials**), create an OAuth client ID, choose **Desktop app**, give it a descriptive name and create it. Download the client JSON to a private local directory, or copy its client ID and client secret for local entry. The supported file has an `installed` credential envelope; Web application credentials, service-account JSON and OAuth token files are not accepted. Do not configure a public redirect server: Studio uses a temporary local loopback callback with PKCE.

**Never commit the JSON, client secret, token files or upload checkpoints to GitHub.** Do not paste them into an issue, chat, screenshot or shared log. Studio never asks for your Google account password; sign in only on Google's own consent page. See [Google OAuth for desktop apps](https://developers.google.com/identity/protocols/oauth2/native-app).

## 3. Connect the exact YouTube channel

1. Start Studio locally as described in [SETUP.md](SETUP.md). Open its YouTube panel. Core and the system browser must run on the same machine for OAuth; headless/remote-browser consent is not supported. Windows uses protected DPAPI storage; Linux requires the explicit private credential key described in the setup guide.
2. Sign in to the intended channel on YouTube, select the correct channel if your Google account manages several, then open [YouTube advanced account settings](https://www.youtube.com/account_advanced). Copy the **Channel ID**, not the user ID, `@handle`, display name or channel URL. The expected format is `UC` followed by 22 characters (24 total). See [Google's channel ID instructions](https://support.google.com/youtube/answer/3250431).
3. In Studio enter an account label and the exact channel ID. Either select the downloaded **Google Desktop OAuth JSON file** or manually enter both **OAuth client ID** and **OAuth client secret**. Save the account configuration locally. Saving is not authorization.
4. Select that account, choose **Prepare authorization** (*Yetkilendirme hazırla*), then **Open Google authorization in browser**. Use your normal system browser, verify the Google domain and select the correct account/channel. Review consent. The link expires after five minutes; if it expires, prepare a new one. Do not share the authorization URL or callback parameters.
5. Return to Studio and check status. If necessary, choose **Verify saved account** (*Kayıtlı hesabı doğrula*). A wrong channel or denied scope must not be treated as a verified connection; select the correct channel and reconnect instead of changing IDs blindly.

| Status | Meaning / next step |
| --- | --- |
| `not_connected` | Account configured, no saved token; authorize first. |
| `authorizing` | Consent in progress; finish in the browser. |
| `saved_token` | Protected token exists locally, but the channel is not freshly verified; use Verify saved account. |
| `connected` | Exact channel verified within the last five minutes. This is not a permanent login or API availability guarantee. Verify again when stale; provider operations recheck ownership. |
| `authorization_failed`, `channel_verification_failed`, `verification_failed`, `credential_error` | Check channel identity, test-user access, consent, quota, connectivity and protected storage; verify or reconnect as appropriate. |

**Check local status** does not call Google. Explicit verification can refresh the token and contact Google; a saved token alone is not permission to assume the intended channel is connected.

## 4. First authorized upload

Only after live validation is explicitly approved, import a small video you own or have permission to publish into the Media library. In **Upload video**, choose the verified account and source asset, enter the title and optional description/tags/category, and accurately choose the required made-for-kids setting. Optionally select a registered PNG or JPEG thumbnail no larger than **2 MiB** (recommended 1280 x 720); this is Studio's limit even if Google's API permits larger files. The chosen asset must remain intact. Leave visibility **Private** for a first authorized test.

- **Private** (default): not publicly available; intended for controlled testing. Studio resets to private after submitting an upload.
- **Unlisted**: an explicit choice; anyone with the link may be able to view/share it. It is not private.
- **Public**: requires explicit per-upload confirmation. It is not the default, and public publishing remains HOLD for this development candidate.

The manually configured completed-source workflow creates private uploads only. Studio checks returned video identity, channel and visibility. Verify the result in the correct YouTube Studio channel before treating an authorized live test as successful. A queued job, an HTTP response or a saved token does not itself prove a successful upload.

## 5. Recovery and account removal

If an upload stops after a possible provider effect, inspect the existing job and video rather than creating a second upload. A valid protected checkpoint may resume the same upload or retry only a failed thumbnail after completed-video verification. A missing/expired/invalid ambiguous checkpoint is not permission to start over. A proven pre-upload disk-space wait can be retried after freeing space. Do not manually remove checkpoints or copy protected credentials between machines; offline Studio backups do not contain provider credentials or resumable checkpoints.

To remove an account, select it and use **Remove local account** (*Yerel hesabı sil*), then confirm. Deletion is blocked while associated work is queued, running, waiting for space, awaiting review or otherwise unresolved, including uncertain upload checkpoints and unfinished workflows. Resolve work first; do not force-delete local files. Successful removal affects the local account and protected local configuration only; it does not revoke Google's authorization or delete YouTube videos/playlists. To revoke the Google grant separately, review your [Google Account connections](https://myaccount.google.com/connections).

For overall installation, offline operation and release restrictions see [SETUP.md](SETUP.md) and [CAPABILITIES.md](CAPABILITIES.md).

## Interrupted final response

Studio retains the resumable session if the last media PUT receives an incomplete success response. It checks that same session for the completed video and its channel identity. An unresolved outcome remains available for review. The protocol check uses an empty PUT with the total byte length in Content-Range. [YouTube resumable upload protocol](https://developers.google.com/youtube/data/guides/using_resumable_upload_protocol)
