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
the arguments of a job are stored and shown. Pass the variables of
`githubapp.GitAuthEnv` in the job's environment, or set `SSH_CLIENT_KEY` and use
an SSH URL.

flynn-receiver takes the app's build lease in the controller before it builds.
A taffy deploy started while a `git push` or another deploy of the app is
building fails with `a git push to this app is in progress` and builds
nothing (see [Apps](../docs/content/apps.md#one-build-at-a-time)).
