- **A closed network on macOS is described as it behaves: the machine's own network addresses
  count as loopback** (muster #952, every runtime with a sandbox). Nothing changes in what a
  session can reach. A closed session connects to nothing off the machine, and it does reach a
  service that listens on one of the machine's own addresses, a LAN or VPN address included; no
  rule of the platform refuses that. **What to do:** give a service that a closed session must not
  use its own authentication.
