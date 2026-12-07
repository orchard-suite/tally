package azure

import (
	"context"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

// Credential is the pod's identity as an Azure SDK credential, for the
// clients that take one, such as the broker's.
func Credential(id Identity) azcore.TokenCredential { return credential{id: id} }

type credential struct{ id Identity }

func (c credential) GetToken(ctx context.Context, o policy.TokenRequestOptions) (azcore.AccessToken, error) {
	audience := ARM
	if len(o.Scopes) > 0 {
		audience = strings.TrimSuffix(o.Scopes[0], "/.default")
	}
	t, life, err := signIn(ctx, c.id, audience)
	if err != nil {
		return azcore.AccessToken{}, err
	}
	return azcore.AccessToken{Token: t, ExpiresOn: time.Now().Add(life)}, nil
}

// PostgresAudience is the audience of an Azure Database for PostgreSQL
// sign-in.
const PostgresAudience = "https://ossrdbms-aad.database.windows.net"
