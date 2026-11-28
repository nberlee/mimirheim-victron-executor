# Security policy

This executor runs as root on a Victron GX device and writes settings that decide when a battery charges and discharges. A flaw in it can cost money or stress a battery, so please report security problems privately rather than in a public issue.

## Reporting a vulnerability

Use GitHub's private vulnerability reporting: the **Security** tab of this repository, then **Report a vulnerability**. Include what an attacker needs (network access to the MQTT broker, to the GX, a crafted schedule payload), what they can make the executor do, and the version (`mimirheim-victron-executor version`, or `/state`).

You can expect an acknowledgement within a week. Fixes are released as a new version; the advisory is published once a fixed release is available.

## Scope

In scope:

- anything that lets a schedule payload, an MQTT message or an HTTP request make the executor write values outside what its configuration and policy allow, or write while the manual override is set;
- anything that defeats the fail-safe: a stale or invalid plan that keeps executing, or Dynamic ESS left enabled after the executor has lost track of what it wrote;
- the install and uninstall scripts.

Out of scope:

- the security of the MQTT broker, the GX itself, Venus OS or VRM;
- the HTTP status endpoint being reachable by anyone who can reach it: it listens on `127.0.0.1` by default, and binding it to another interface requires setting `http.allow_non_loopback` explicitly. Doing so is a configuration choice; a way to reach it on another interface without that setting is in scope;
- a schedule that is valid but economically bad. That is the optimiser's decision.
