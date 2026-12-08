package session

import (
	"net/url"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-cd/v3/test/e2e/fixture"
)

// Consequences implements the "then" part of given/when/then for session/logout tests.
type Consequences struct {
	context *Context
	actions *Actions
}

// ActionShouldSucceed asserts that the last action completed without error.
func (c *Consequences) ActionShouldSucceed() *Consequences {
	c.context.T().Helper()
	if c.actions.lastError != nil {
		c.context.T().Errorf("expected action to succeed, got error: %v", c.actions.lastError)
	}
	return c
}

// ActionShouldFail asserts that the last action returned an error and passes
// it to the callback for further inspection.
func (c *Consequences) ActionShouldFail(block func(err error)) *Consequences {
	c.context.T().Helper()
	if c.actions.lastError == nil {
		c.context.T().Error("expected action to fail, but it succeeded")
		return c
	}
	block(c.actions.lastError)
	return c
}

// AndCLIOutput passes the CLI output and error from the last action to the
// callback for custom assertions.
func (c *Consequences) AndCLIOutput(block func(output string, err error)) *Consequences {
	c.context.T().Helper()
	block(c.actions.lastOutput, c.actions.lastError)
	return c
}

// LogoutShouldRedirectToEndSessionEndpoint asserts that the last LogoutViaHTTP redirected to the
// mock OIDC server's end_session_endpoint with the named token as id_token_hint.
func (c *Consequences) LogoutShouldRedirectToEndSessionEndpoint(tokenName string) *Consequences {
	c.context.T().Helper()
	location := c.logoutRedirect()
	require.NotNil(c.context.T(), mockServer, "the mock OIDC server is not running; call WithDirectOIDC first")

	query := location.Query()
	location.RawQuery = ""
	assert.Equal(c.context.T(), mockServer.Issuer()+"/logout", location.String())
	assert.Equal(c.context.T(), c.actions.getTokenStore()[tokenName], query.Get("id_token_hint"))
	assert.Equal(c.context.T(), mockServer.Config().ClientID, query.Get("client_id"))
	assert.NotEmpty(c.context.T(), query.Get("post_logout_redirect_uri"))
	return c
}

// LogoutShouldRedirectToArgoCD asserts that the last LogoutViaHTTP redirected back to Argo CD
// rather than to the OIDC provider.
func (c *Consequences) LogoutShouldRedirectToArgoCD() *Consequences {
	c.context.T().Helper()
	location := c.logoutRedirect()
	if mockServer != nil {
		assert.NotContains(c.context.T(), location.String(), mockServer.Issuer())
	}
	assert.Empty(c.context.T(), location.Query().Get("id_token_hint"))
	return c
}

func (c *Consequences) logoutRedirect() *url.URL {
	c.context.T().Helper()
	require.NotNil(c.context.T(), c.actions.lastLogoutRedirect, "no logout redirect recorded; call LogoutViaHTTP first")
	location := *c.actions.lastLogoutRedirect
	return &location
}

// Given returns the Context to allow chaining back to setup.
func (c *Consequences) Given() *Context {
	return c.context
}

// When returns the Actions to allow chaining back to actions.
func (c *Consequences) When() *Actions {
	time.Sleep(fixture.WhenThenSleepInterval)
	return c.actions
}
