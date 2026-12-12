package sandbox

// BaseURL returns the runner address a client talks to.
func (c *Client) BaseURL() string { return c.base.String() }
