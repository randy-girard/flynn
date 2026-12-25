# Taffy

Taffy clones a Git repository and deploys it through `flynn-receiver` (the same
builder gitreceive uses for `git push`). Dashboard GitHub deploys and
`flynn github:deploy` start a taffy job with an HTTPS clone URL. The URL has no
credentials: a GitHub App deploy passes a token for that one repository as git
configuration in the job's environment (`GIT_CONFIG_*`,
`githubapp.GitAuthEnv`), and taffy drops it after the clone.

`clone_url` goes into the release meta, which every reader of the app can see.
Taffy and flynn-receiver remove a user and password from it, whoever passes the
URL.

flynn-receiver takes the app's build lease in the controller before it builds.
A taffy deploy started while a `git push` or another deploy of the app is
building fails with `a git push to this app is in progress` and builds
nothing (see [Apps](../docs/content/apps.md#one-build-at-a-time)).
