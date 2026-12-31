# A setting gets a command, not a screen

Status: **Accepted, in force for new work** (the owner, 2026-12-31). The same rule holds in every repo we own.

## Decision

- **No settings screen unless it is really needed.** A setting is reached by MCP, API or CLI, with help and a usage guide.
- **Build no more than is needed.** First ask whether the setting is needed at all: a good default beats a setting.
- **One tool path is enough to start,** the one this repo already has. A repo with none does not have to add one until it has a setting to offer.
- **Done means** an agent can find the setting, read it, change it and undo it from the help and the guide alone, without reading the source.
- **A screen is right only when** an agent cannot or must not do it for the person. The issue names which case applies:
  - their own sign-in, password, passkey or devices
  - consent and privacy
  - approving a risky change, or an emergency stop
  - a personal choice made by looking: language, theme, notifications
  - a product whose users have no agent and no command line
- **No screen does not mean no lock.** Grants, credentials, production and anything that runs outside the sandbox still wait for the owner's
  approval. An agent never approves its own change.

## Why

People mostly change settings by asking an agent. In one of our apps, 129 of 132 settings changes in about three weeks were made by agents, while its
settings page had grown to 18 sections. A screen also costs a drawing, every state, the phone view, each language, tests, reviews and upkeep.

## What it does not change

Screens that exist stay, and so do screens the owner has already approved. The screens where people do their work are not settings.

## Rejected

- **A screen for every setting, with the command later:** the costly part first, for the path people use least.
- **A CI check that refuses settings screens:** a machine cannot judge "really needed". Whoever plans and reviews the change asks.
