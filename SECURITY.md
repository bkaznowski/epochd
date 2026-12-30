# Security

epochd changes the memory of other running programs, and on Kubernetes its agent can reach
any process on a node. If you find a way to misuse that, please report it privately.

## Reporting a vulnerability

Use [**Report a vulnerability**](https://github.com/bkaznowski/epochd/security/advisories/new)
on GitHub. Only you and the maintainer can see the report. Please do not describe the problem
in a public issue. If the link does not work, open an issue that only asks for a private way
to get in touch.

It helps to include:

- what someone could do with it, and what access they need first
- the steps to reproduce it
- the output of `epochd version`, and how you run epochd: the command, the Go library, the
  GitHub Action or Kubernetes

One person maintains epochd in their spare time, so a reply can take some days. You will be
told whether the report is confirmed, and credited in the release that fixes it unless you
would rather not be. Please keep the details private until that release is out.

## Supported versions

Only the [latest release](https://github.com/bkaznowski/epochd/releases/latest) gets security
fixes.

## What counts

For example:

- calling the controller or an agent without a valid token or client certificate
- using the controller's API to do more than change the clock of pods
- `epochd` or `faketime` letting a user affect a program that they could not already trace
- the GitHub Action or the release files running or containing something they should not

These are how epochd works, and are not vulnerabilities:

- Whoever may use epochd in a cluster can change the clock of any pod in it, and the agent
  itself is [close to root on its node](deploy/README.md#what-the-agent-can-do). Install it
  only where you would already give the people who can use it root on the nodes.
- Tokens cross the network in clear text until you [set up TLS](deploy/README.md#tls).
- `--allow-unauthenticated` turns authentication off.
- A program on a fake clock can accept expired certificates and tokens. That is what the
  fake clock is for.
