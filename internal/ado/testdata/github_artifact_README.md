# GitHub Development-panel recording

Source: sanitized live recording supplied by the maintainer on 2026-12-06. The maintainer captured
these shapes in a live Azure DevOps organisation and replaced every organisation,
project, repository, ID, title, person and check name with the supplied placeholders.
Only `checkResults` was trimmed (2 of 61); all other supplied response fields and null
patterns are preserved. This implementation run did not perform a live Azure lookup.

- `github_artifact_relations.json`: relations from
  `az boards work-item show --id 101 --expand relations`.
- `github_artifact_request.json`: the board UI's request body, reproduced with
  `az rest --resource 499b84ac-1321-427f-aa17-267ca6975798 --method post` against
  `https://dev.azure.com/{org}/_apis/Contribution/HierarchyQuery/project/{projectId}?api-version=7.1-preview.1`.
- `github_artifact_response.json`: recorded response, resolving the PR to
  `example-org/example-service#42`.
- `github_artifact_unknown_repo.json`: synthetic envelope expressing the recorded
  failure behavior: an unknown repository identifier is omitted from `resolvedLinkItems`.
- `github_artifact_unknown_pr.json`: recorded unknown-PR item. Its constructed URL
  and repository are insufficient: null `state` means unresolved.

The GUID preceding `%2f` is the repository's internal ID within the organisation's
GitHub connection, not a connection ID. `githubconnections` and its repos endpoint do
not expose this ID. `itemType` 1 means PR, 2 means commit. `workItemId` is required;
omitting it returned `{"errorMessage":"Must have project context if 'workItemId' is not present"}`.
Results must be matched by `(itemType, repoInternalId, numberOrSHA)`, never position.
The production request intentionally excludes commit identifiers.

This is an internal web-UI contribution on a preview API. All unavailable, denied,
malformed or incomplete lookups retain unresolved coverage and the existing hold
when there are no usable refs. GitHub polling remains authoritative for adoption
and gates. Tests use only these placeholders and synthetic project IDs.
