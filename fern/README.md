# Contribute to GPU Operator Documentation

This guide covers how to change, validate, and submit updates to the GPU Operator product documentation.
Human contributors and AI coding agents follow the same workflow.

## Find the Content

The documentation source is organized by version and product area.
Each *release snapshot* contains the complete documentation for one released version.

| Path | Contents |
| --- | --- |
| `fern/versions/dev/pages/` | Pages for the *Dev version*, which reflects the main branch. |
| `fern/versions/dev.yml` | Navigation for the Dev version. |
| `fern/versions/v<version>/pages/` | Pages for a released version, for example `fern/versions/v26.7/pages/`. |
| `fern/versions/v<version>.yml` | Navigation for a released version. |
| `fern/docs.yml` | Site-wide configuration. |

Under the `pages/` directory, each product area has its own subdirectory.

## Choose the Target Version

Make new content and fixes in the Dev version first.
Changes to the Dev version do not alter a released version automatically.
To apply a change to a released version, make a *backport* by updating the matching release snapshot.
Update each release snapshot that requires the change, and update its navigation file when you add, move, or remove a page.

## Make a Change

1. Edit the page in the `pages/` directory for the target version.
2. Update the navigation file for that version when you add, move, or remove a page.
3. Use existing pages in the same product area as a reference for structure, components, and formatting.
4. Keep each pull request focused on one concern.

Refer to [Markdown basics](https://buildwithfern.com/learn/docs/writing-content/markdown-basics) and nearby pages for information about styling and organizing pages.

## Validate Your Changes

Install Node.js 22 or newer and jq.
Then run the following commands from the repository root:

```sh
npm install --global "fern-api@$(jq -er .version fern/fern.config.json)"
fern check --warnings
fern docs md check
fern docs broken-links --strict
fern docs dev
```

The first command installs the Fern command-line interface at the version pinned in `fern/fern.config.json`.
The next three commands validate the configuration, MDX syntax, and internal links.
The final command starts a local preview server.
Open the local address that the command prints to review your changes.

The preview workflow runs `fern check` on each approved pull request commit.

## Submit a Pull Request

Follow the contribution process in [CONTRIBUTING.md](../CONTRIBUTING.md).
Link the pull request to an issue that you have been assigned, and sign off each commit.

Each *hosted preview* is built from a pull request commit.
A copy-pr-bot integration mirrors trusted or maintainer-approved commits to `pull-request/<N>` branches, which trigger the preview workflow.
Maintainers review workflow and documentation changes before they approve a commit for preview.

## Guidance for AI Agents

Read [AGENTS.md](../AGENTS.md) before you edit any file in this directory.
The following rules apply to documentation work:

* Edit only the version directories that the task requires.
* Update the matching navigation file whenever you add, move, or remove a page.
* Do not change the workflow files under `.github/workflows/` or any repository secrets.
* Do not open, push to, or comment on issues or pull requests without explicit confirmation from the user.
* Do not commit credentials, tokens, or other secrets.

### Production Publication

Every push to the main branch that changes `fern/**` publishes the Fern site.
