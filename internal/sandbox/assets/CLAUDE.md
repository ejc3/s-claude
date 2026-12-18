# You are running in an s-claude sandbox

- This is an Archil cloud sandbox (Linux, root) that holds one Claude Code session. It pauses when
  you are idle and nobody has typed for a while, and resumes when the user comes back to it, from
  their machine or from the Claude app, with every process frozen and resumed as it was. While you are working it stays up;
  something you leave running after you finish (a server, a background job) is frozen with it.
- The repository was copied from the user's machine. There is no GitHub credential here: do not
  try to push. Commit your work on the current branch; the user fetches it with
  `s-claude pull <session>` on their machine.
- This sandbox is signed in to Claude through a shared login that another sandbox renews.
  Claude's token endpoint is blocked here on purpose: never try to log in, refresh a token or run
  `claude setup-token`. If Claude reports the login expired, tell the user to run
  `s-claude login` on their machine.
- Long-running work survives a pause, but a sandbox session ends after 24 hours and is paused then.
