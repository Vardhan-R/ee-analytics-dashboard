package jira

import "context"

// Myself is the account the credentials belong to. JQL date literals are interpreted in TimeZone.
type Myself struct{ AccountID, DisplayName, TimeZone string }

// Myself returns the authenticated account (AccountID is the user key or name on Data Center).
func (c *Client) Myself(ctx context.Context) (*Myself, error) {
	root, _, err := c.api(ctx)
	if err != nil {
		return nil, err
	}
	var e entity
	if err := c.get(ctx, root+"/myself", nil, &e); err != nil {
		return nil, err
	}
	return &Myself{AccountID: e.user(), DisplayName: e.DisplayName, TimeZone: e.TimeZone}, nil
}

// Project is a Jira project.
type Project struct{ ID, Key, Name, TypeKey, Style string }

func (e entity) project() Project {
	return Project{ID: string(e.ID), Key: e.Key, Name: e.Name, TypeKey: e.TypeKey, Style: e.Style}
}

// ListProjects returns every project visible to the account.
func (c *Client) ListProjects(ctx context.Context) ([]Project, error) {
	root, cloud, err := c.api(ctx)
	if err != nil {
		return nil, err
	}
	var raw []entity
	if cloud {
		raw, _, err = paged[entity](ctx, c, root+"/project/search")
	} else {
		err = c.get(ctx, root+"/project", nil, &raw)
	}
	if err != nil {
		return nil, err
	}
	return convert(raw, entity.project), nil
}

// GetProject returns one project by id or key.
func (c *Client) GetProject(ctx context.Context, idOrKey string) (*Project, error) {
	id, err := segment(idOrKey)
	if err != nil {
		return nil, err
	}
	root, _, err := c.api(ctx)
	if err != nil {
		return nil, err
	}
	var e entity
	if err := c.get(ctx, root+"/project/"+id, nil, &e); err != nil {
		return nil, err
	}
	p := e.project()
	return &p, nil
}

// Status is a workflow status; CategoryKey is "new", "indeterminate" or "done".
type Status struct{ ID, Name, CategoryKey, ScopeProjectID string }

func (e entity) status() Status {
	return Status{ID: string(e.ID), Name: e.Name, CategoryKey: e.Category.Key, ScopeProjectID: e.scope()}
}

// ListStatuses returns every status of the site, including project-scoped ones.
func (c *Client) ListStatuses(ctx context.Context) ([]Status, error) {
	return list(ctx, c, "/status", entity.status)
}

// IssueTypeStatuses lists the statuses one issue type can be in within a project.
type IssueTypeStatuses struct {
	IssueTypeID, IssueTypeName string
	Statuses                   []Status
}

// ProjectStatuses returns the valid statuses of a project, per issue type.
func (c *Client) ProjectStatuses(ctx context.Context, projectIDOrKey string) ([]IssueTypeStatuses, error) {
	id, err := segment(projectIDOrKey)
	if err != nil {
		return nil, err
	}
	return list(ctx, c, "/project/"+id+"/statuses", func(e entity) IssueTypeStatuses {
		return IssueTypeStatuses{IssueTypeID: string(e.ID), IssueTypeName: e.Name, Statuses: convert(e.Statuses, entity.status)}
	})
}

// Resolution is an issue resolution.
type Resolution struct{ ID, Name string }

// ListResolutions returns every resolution of the site.
func (c *Client) ListResolutions(ctx context.Context) ([]Resolution, error) {
	return list(ctx, c, "/resolution", func(e entity) Resolution { return Resolution{ID: string(e.ID), Name: e.Name} })
}

// IssueType is an issue type; ScopeProjectID is set for team-managed (project-scoped) types.
type IssueType struct {
	ID, Name       string
	Subtask        bool
	ScopeProjectID string
}

// ListIssueTypes returns every issue type visible to the account.
func (c *Client) ListIssueTypes(ctx context.Context) ([]IssueType, error) {
	return list(ctx, c, "/issuetype", func(e entity) IssueType {
		return IssueType{ID: string(e.ID), Name: e.Name, Subtask: e.Subtask, ScopeProjectID: e.scope()}
	})
}

// Field is a system or custom field definition.
type Field struct {
	ID, Name                              string
	Custom                                bool
	SchemaType, SchemaItems, SchemaCustom string
	ScopeProjectID                        string
}

// ListFields returns every system and custom field of the site.
func (c *Client) ListFields(ctx context.Context) ([]Field, error) {
	return list(ctx, c, "/field", func(e entity) Field {
		return Field{
			ID: string(e.ID), Name: e.Name, Custom: e.Custom,
			SchemaType: e.Schema.Type, SchemaItems: e.Schema.Items, SchemaCustom: e.Schema.Custom,
			ScopeProjectID: e.scope(),
		}
	})
}

// list fetches an unpaged JSON array below the deployment's REST root.
func list[T any](ctx context.Context, c *Client, path string, conv func(entity) T) ([]T, error) {
	root, _, err := c.api(ctx)
	if err != nil {
		return nil, err
	}
	var raw []entity
	if err := c.get(ctx, root+path, nil, &raw); err != nil {
		return nil, err
	}
	return convert(raw, conv), nil
}

func convert[T any](in []entity, conv func(entity) T) []T {
	out := make([]T, len(in))
	for i, e := range in {
		out[i] = conv(e)
	}
	return out
}
