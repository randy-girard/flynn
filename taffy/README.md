# Taffy

Taffy clones a Git repository and deploys it through `flynn-receiver` (the same
builder gitreceive uses for `git push`). Dashboard GitHub deploys and
`flynn github:deploy` start a taffy job with an HTTPS clone URL. The URL has no
credentials: a GitHub App deploy passes a token for that one repository in the
job's environment (`FLYNN_GIT_CLONE_TOKEN`), with a git credential helper for
that one URL (`GIT_CONFIG_*`, see `githubapp.GitAuthEnv`). Taffy drops them after
the clone.

`clone_url` goes into the release meta, which every reader of the app can see.
Taffy, flynn-receiver and the controller remove a user and password from it,
whoever passes the URL.

To run taffy by hand for a private repository, do not put a token in the URL:
the arguments of a job are stored and shown. Use one of these in the job's
environment:

- For an HTTPS URL, the token and a git credential helper that prints it, for
  this URL only:

  ```
  FLYNN_GIT_CLONE_TOKEN=<token>
  GIT_CONFIG_COUNT=1
  GIT_CONFIG_KEY_0=credential.<clone url>.helper
  GIT_CONFIG_VALUE_0=!f() { test "$1" != get || printf 'username=x-access-token\npassword=%s\n' "$FLYNN_GIT_CLONE_TOKEN"; }; f
  ```

- For an SSH URL, `SSH_CLIENT_KEY` with the private key and `SSH_CLIENT_HOSTS`
  with the `known_hosts` lines of the server.

flynn-receiver takes the app's build lease in the controller before it builds.
A taffy deploy started while a `git push` or another deploy of the app is
building waits for that build, up to twice the longest build time. It ends
without a deploy when a deploy of the same branch that was started later is live
by then (see [Apps](../docs/content/apps.md#one-build-at-a-time)).
