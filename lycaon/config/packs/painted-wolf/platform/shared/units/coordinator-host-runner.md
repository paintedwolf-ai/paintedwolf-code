---
description: >-
  Running commands, builds, tests, or terminal sessions on the host inside a
  sandbox, and declaring the resources each run needs.
slot: execution
order: 30
attaches: [command_mutation, terminal_open]
modes: [investigate, orchestrate]
hosts: [coordinator]
---
### Sandbox and worker checks

Finish shared setup before dispatching dependent workers; workers run source checks in isolated branches. Review results and resolve decisions. Workers cannot expand the access available to this chat.
