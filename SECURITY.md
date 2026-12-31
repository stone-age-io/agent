# Security policy

## Reporting a vulnerability

Open the [Security tab](https://github.com/stone-age-io/agent/security) and choose
**Report a vulnerability**. The report stays private until there is a fix.
Please do not open a public issue for anything that lets someone run a command they should not, or read a credential.

This is a one-maintainer project. Expect an acknowledgement within 5 working
days and a first assessment within 15. If you have heard nothing after two
weeks, write in the report again: the notification was missed.

## Supported versions

Only the newest release gets fixes. There are no maintenance branches, before
or after 1.0, so upgrade to get a fix.

## What to look at first

The agent runs as a service, often with high privileges, and does what a NATS
message asks. The checks that matter are:

- **What a command may do.** `exec` runs only the scripts and commands in the
  configured allowlist, and service control only the listed services.
- **Who can send one.** The agent does not check the sender. The NATS server
  does, through the permissions of the sender's role, so a publish permission on
  `{prefix}.{code}.cmd.>` is control of that machine.
- **The files it writes.** The NATS credential, the Nebula config and its keys
  must be readable by the agent's account only.

Authorization on the platform side is in the
[platform's policy](https://github.com/stone-age-io/platform/blob/main/SECURITY.md).
