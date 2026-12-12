# leaflow-go

Go SDK for the Leaflow platform, generated from the [leaflowapis](https://github.com/leaflowapis/leaflowapis) contracts.
Each service is a module, and tags use the module path prefix.

```sh
go get github.com/leaflowapis/leaflow-go/compute
```

```go
import computev2 "github.com/leaflowapis/leaflow-go/compute/v2/server"

client, err := computev2.NewClient("https://compute.leaflow.cloud", securitySource)
```

```go
import (
	"github.com/leaflowapis/leaflow-go/auth"
	iamv1 "github.com/leaflowapis/leaflow-go/iam/v1/server"
)

// Loads from LEAFLOW_CREDENTIALS (file path, inline JSON, or Base64 JSON),
// LEAFLOW_CREDENTIALS_BASE64, or split LEAFLOW_SERVICE_ACCOUNT_* env vars.
ts, err := auth.NewTokenSourceFromEnv()
if err != nil {
	return err
}

// Option 1: wire into any generated ogen SecuritySource
type saSecurity struct{ ts *auth.TokenSource }

func (s saSecurity) BearerAuth(ctx context.Context, _ iamv1.OperationName) (iamv1.BearerAuth, error) {
	tok, err := s.ts.Token(ctx)
	return iamv1.BearerAuth{Token: tok}, err
}

client, err := iamv1.NewClient("https://iam.leaflow.cloud", saSecurity{ts: ts})

// Option 2: or use ts.HTTPClient() directly for any HTTP / custom client calls
```

You can also construct credentials without a JSON file:

```go
creds, err := auth.ParseCredentialsString(base64OrJSON)
// or for externally generated / uploaded Ed25519 keys:
creds, err := auth.CredentialsFromParts(saID, keyID, privateKeyPEMOrBase64, "")
ts, err := auth.NewTokenSource(creds)
```

`securitySource` implements the generated `SecuritySource` interface. Optional and nullable inputs use native Opt/Nil.

## Regenerate

```sh
python3 scripts/generate.py
```

The contract version is recorded in `CONTRACTS_REF`. `CONTRACTS_DIR` may point to a clean checkout at that ref.
