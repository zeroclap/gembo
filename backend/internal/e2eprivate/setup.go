package e2eprivate

import (
	"context"
	"fmt"

	"github.com/zeroclap/gembo/internal/domain"
)

// SetUp makes a run ready to start the services that trade. gembo signs in and
// stores the keys of the test accounts, as an operator does. The direct client
// signs in by itself, so that the cleanup needs nothing of gembo.
func SetUp(ctx context.Context, gembo *GemboCLI, api *HTTPAPI, email, password string, creds []domain.ExchangeCredential) error {
	if err := api.SignIn(ctx, email, password); err != nil {
		return err
	}
	if err := gembo.SignIn(ctx, email, password); err != nil {
		return fmt.Errorf("sign in: %w", err)
	}
	if err := gembo.SignInStaff(ctx, email, password); err != nil {
		return fmt.Errorf("sign in to the admin API: %w", err)
	}
	for _, cred := range creds {
		id, err := gembo.AddCredential(ctx, cred)
		if err != nil {
			return fmt.Errorf("store the %s credential: %w", cred.ExchangeID, err)
		}
		api.UseCredential(cred.ExchangeID, id)
	}
	return nil
}
