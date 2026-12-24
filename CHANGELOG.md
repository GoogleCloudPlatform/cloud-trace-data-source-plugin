# Changelog
## 1.5.4 (2026-12-24)
* **Bug Fixes:**
  * Report trace searches and health checks that time out as timeouts. Since 1.5.3, a trace search that timed out showed "request failed; check the configured credentials and data source settings".
  * Show invalid query errors as Cloud Trace returns them, even when the query contains text that looks like a credential error.
  * Log the cause of credential file errors on the Grafana server, without the configured path. Since 1.5.3 the cause was not reported anywhere.

## 1.5.3 (2026-12-24)
* **Security:**
  * Route outbound credential, service account impersonation, and GCE metadata HTTP requests through scoped Grafana plugin SDK `backend/httpclient` clients instead of the Google library defaults (honoring data source HTTP timeouts and `pluginsForceTls13` while excluding `BasicAuth`, custom headers, `tlsSkipVerify`, and per-request contextual middlewares such as HAR capture so token traffic is never recorded; closing idle connections on disposal; and bypassing `HTTP_PROXY` with short timeouts for link-local metadata requests).
  * Sanitize upstream and credential errors across both `Error`-level server logs and query, resource, health check, and client initialization responses (keeping genuine non-credential gRPC status codes and messages without outer wrapper text or `DebugInfo`, local validation errors, and at most an allowlisted OAuth2 error code or HTTP status code for credential failures), preventing raw OAuth2/IAM response bodies or HTML error pages from leaking.
* **Dependencies:**
  * Replace `github.com/grafana/grafana-google-sdk-go` with direct `cloud.google.com/go/auth` and `cloud.google.com/go/compute/metadata` dependencies (keeping `go 1.27.3` and `toolchain go1.27.5`).

## 1.5.2 (2026-12-23)
* **Security:**
  * Stop reading the `GOOGLE_CLOUD_UNIVERSE_DOMAIN` environment variable, which Grafana does not permit for catalog plugins. The data source `universeDomain` setting is now validated against a built-in allowlist (`googleapis.com`, `s3nsapis.fr`), with `tokenUri` pinned to the matching `https://oauth2.<universeDomain>/token` endpoint.
* **Dependencies:**
  * Build with Go `1.27.5` and update `golang.org/x/net` to `v0.64.0` (`golang.org/x/crypto` to `v0.60.0`) to pick up standard-library and `x/net` security fixes reported by govulncheck.
  * Update frontend build and test dependencies: `parse5` `8.1.1` (CVE-2026-133245), `glob` `14.0.6`, `terser` `5.51.4`, `protobufjs` `7.6.6`, and `semver` `7.8.6` (#120, #121, #123, #125, #126).
* **Upgrade Notes:**
  * **Custom Universe Domain:** `GOOGLE_CLOUD_UNIVERSE_DOMAIN` is no longer used. For S3NS (`s3nsapis.fr`), set `universeDomain: s3nsapis.fr` directly in the data source settings or provisioning YAML (an empty `universeDomain` now always means `googleapis.com`), and you can remove `GOOGLE_CLOUD_UNIVERSE_DOMAIN` (and `forward_host_env_vars` if it was only added for it).

## 1.5.1 (2026-12-17)
* **Security:**
  * Restrict datasource `tokenUri` and `universeDomain` endpoints to `https://oauth2.googleapis.com/token` and `googleapis.com` by default, and pin `token_uri` when building service account credentials, preventing users with datasource write access from redirecting authentication requests or credentials to untrusted hosts.
  * Support custom universe domains (e.g. sovereign cloud environments) exclusively via the server-side `GOOGLE_CLOUD_UNIVERSE_DOMAIN` environment variable rather than arbitrary `jsonData` values.
  * Stop returning raw non-gRPC, transport, or credential-fetch error text (such as OAuth token endpoint response bodies) in health check responses; log full details server-side and return fixed messages instead.
* **Docs:**
  * Remove the obsolete `Download` section from `README.md` (install the plugin from the Grafana catalog).
* **Dependencies:**
  * Update frontend transitive dev dependencies (`cross-spawn` to `7.1.2`, `websocket-driver` to `0.8.3`, `ws` to `8.23.3`) to resolve `osv-scanner` critical/high advisories flagged by Grafana plugin validation.
* **Upgrade Notes:**
  * **Custom Universe Domain:** Deployments using a non-default `universeDomain` (such as `s3nsapis.fr`) must now set `GOOGLE_CLOUD_UNIVERSE_DOMAIN=<domain>` on the Grafana server process (and add `forward_host_env_vars = googlecloud-trace-datasource` under `[plugins]` in `grafana.ini` on Grafana 12.4+). Datasource `jsonData.universeDomain` values that do not match the server-configured domain are rejected.

## 1.5.0 (2026-11-27)
* **Span IDs are now 16-character lowercase hex** (the Cloud Trace v2, OpenTelemetry, and Cloud Logging `spanId` format) instead of decimal, and root spans no longer reference a parent span `0`. Trace-to-logs **Filter by span ID** now matches Cloud Logging entries. Update custom queries or workarounds that relied on decimal span IDs ([#24](https://github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/issues/24))
* Fix the trace list failing when Cloud Trace returns a trace without a root span, show `ListTraces` errors (for example a missing permission or project) instead of an empty table, and return up to 100 traces when max data points is 0
* GCE / Application Default Credentials: an explicit default project now also preselects that project in the query editor instead of the VM's metadata project ([#16](https://github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/issues/16)). A failed lookup of the VM's project is retried after a minute instead of being kept until the page is reloaded ([#117](https://github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/pull/117))
* Config editor: remove the plugin's duplicate default project and service account impersonation fields (the JWT and GCE settings already provide them) and fix the JWT key form not appearing after switching from GCE to JWT ([#113](https://github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/pull/113)). A data source with a stored access token but no authentication type now shows the **Access Token** settings, matching what the backend uses ([#117](https://github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/pull/117))
* Health check: explain how to set a default project instead of showing the raw `projects/` API error ([#114](https://github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/pull/114)). The health check now uses the same authentication settings as queries, and reports success when the project is reachable but has no traces from the last 30 days ([#117](https://github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/pull/117))
* Trace to logs: warn when Grafana's default tags would make Cloud Logging reject the logs query ([#115](https://github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/pull/115)), including when **Use custom query** is on but the query is empty. The settings and README now explain how to rename span tags to Cloud Logging fields, suggest exact `trace:"${__span.traceId}"` queries, and include a working provisioning example ([#117](https://github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/pull/117))
* Errors from Cloud Trace keep their status code and message but no longer include internal error details such as `DebugInfo` ([#117](https://github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/pull/117))
* Trace view: a span without an end time gets a duration of 0 instead of a large negative value ([#117](https://github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/pull/117))
* Upgrade grafana-plugin-sdk-go to v0.303.0 and patch HIGH advisories in build dependencies (nanoid, zod) ([#112](https://github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/pull/112))
* CI: build with Go 1.27.4 and Node 24, run frontend type checks and tests, and run the plugin validator's source-code checks with grafana.com's severities on pull requests, on pushes to `main`, and weekly. Fail when `yarn.lock` is out of date ([#112](https://github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/pull/112), [#117](https://github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/pull/117))
* Release workflow: pass the plugin signing token only to the signing step ([#117](https://github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/pull/117))
* Docs: correct the supported Grafana version (11.2.0+) and move the build instructions to CONTRIBUTING.md ([#117](https://github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/pull/117))
* Update dependencies

## 1.4.0 (2026-07-20)
* Add **Trace to logs** correlation: configure a logs data source (e.g. Google Cloud Logging), span time shifts, tags, and trace/span ID filters — or a custom query — in the data source settings, and spans in the trace view get a "Logs for this span" link (requires Grafana >= 11.2)
* Picking the Trace-to-logs data source seeds default settings (filter by trace ID on, span time shifts `-1h`/`1h`) so a fresh configuration generates a useful logs query instead of an empty one

## 1.3.5 (2026-07-14)
* Expose span status in the trace view: populate `kind`, `statusCode`, and `statusMessage` data frame fields, derived from Cloud Trace span labels (`/error/message`, `/error/name`, and HTTP status code labels per OpenTelemetry HTTP semantics)
* Mark failed spans with an `error: true` tag so they are highlighted with the error icon in the Grafana trace view
* Show the span's `/stacktrace` label in the "Stack Traces" section via the `stackTraces` field
* Document that the Cloud Trace v1 read API does not return span events (`TimeEvents`), so error details are only available from span labels

## 1.3.4 (2026-05-08)
* Upgrade @grafana/google-sdk from 0.0.3 to 0.3.5 to fix ConnectionConfig mutating React props ([#44](https://github.com/GoogleCloudPlatform/cloud-trace-data-source-plugin/issues/44))
* Upgrade @grafana/data, @grafana/runtime, @grafana/ui to ^11.0.0
* Raise minimum supported Grafana version to 11.2.0
* Update @types/react from ^17.0.2 to ^18.2.0 to match React 18 runtime
* Fix stale project ID persisting in query editor when switching between datasources

## 1.3.3 (2026-04-05)
* Add Project List Filter to restrict which projects appear in dropdowns using regex patterns
* Fix race condition in variable query where default project was set via unawaited promise

## 1.3.2 (2026-03-18)
* Fix project dropdown search failing with "contains global restriction" error
* Return error responses as JSON so Grafana displays actual error messages instead of generic "Unexpected error"
* Suppress duplicate error toast notifications — errors now only appear in the inline alert
* Fix inline error alert showing raw JSON instead of the error message text

## 1.3.1 (2026-03-15)
* Improve project dropdown performance with AsyncSelect and server-side search
* Cache default project list to reduce redundant backend requests
* Cap ListProjects results to 100 for performance
* Use Grafana UI components (Field, Input, Alert) in ConfigEditor and QueryEditor
* Fix log levels from Warn to Error for GCE and ListProjects errors
* Add request URL parsing for project search query support
* Add .gitattributes for GitHub language statistics
* Enhance filterQuery to skip empty traceID and missing projectId queries
* Add null safety guard in addLinksToTraceIdColumn
* Persist default query values via onChange in QueryEditor
* Fix resource leak: close trace client when resource manager init fails
* Fix direct props mutation in ConfigEditor service account impersonation

## 1.3.0 (2026-03-09)
* Support OAuth passthrough authentication
* Add universe domain support
* Add HTML error sanitization (frontend and backend)
* Add pagination to ListProjects using gRPC v3 Resource Manager client
* Add annotation support
* Improve error responses in CallResource (return proper HTTP status codes)
* Add authentication type selector dropdown in ConfigEditor
* Migrate build tooling from @grafana/toolkit to webpack
* Update dependencies

## 1.2.0 (2025-04-08)
* Support new Access Token auth type

## 1.1.0 (2023-10-07)
* Support service account impersonation
* Support the project and trace id variables
* Update dependencies

## 1.0.0 (2023-06-16)

Initial release.
