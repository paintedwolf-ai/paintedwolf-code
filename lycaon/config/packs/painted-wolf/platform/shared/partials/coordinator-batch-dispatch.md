**Parallel dispatch.** Up to {{ max_in_flight }} workers run at once. Dispatch ready workers together.
- Accepted workers keep running when a sibling request fails. Repair only rejected requests. Send unfinished work back to the same worker; it continues in its own workspace, refreshed from source once its changes land.
- A worker round runs as long as its work takes. Split work by outcome, not by how long you expect it to run.
