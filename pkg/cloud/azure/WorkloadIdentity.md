# Workload identity on self-managed Azure clusters

Pods that call Azure (Cluster API's Azure provider, Velero) need Microsoft
Entra ID credentials. With
[Workload Identity](https://azure.github.io/azure-workload-identity/docs/) no
client secret is stored for them: a pod exchanges its Kubernetes ServiceAccount
token for an Entra ID access token. AKS clusters skip all of this; see the
[AKS design](../../../docs/development/specs/2026-08-11-aks-support-design.md).

Crossplane still signs in with the service principal's client secret, and so
does Cluster API on AKS. The cluster keeps that secret as a Sealed Secret, and
it expires after one year. The
[Azure guide](../../../docs/setup/azure.md#before-you-start) has the command to
renew it.

## How a pod gets a token

1. The pod sends its signed ServiceAccount token to Entra ID.
2. Entra ID reads the token's issuer URL and fetches the discovery document
   from it.
3. The discovery document points at the JWKS document, which holds the public
   keys the cluster signs ServiceAccount tokens with. Entra ID fetches it too.
4. Entra ID checks the token's signature with those keys and returns an access
   token.

The Azure docs have a
[sequence diagram](https://azure.github.io/azure-workload-identity/docs/installation/self-managed-clusters/oidc-issuer.html#sequence-diagram).

Entra ID only accepts ServiceAccounts it was told about. Each one needs a
federated identity credential that ties the ServiceAccount to a managed
identity.

## What clusteraid sets up

- Crossplane creates the storage account, the `capi` managed identity, its role
  assignment and its federated identity credentials. KubeAid's
  [`crossplane-compositions`](https://github.com/Obmondo/KubeAid/tree/master/argocd-helm-charts/crossplane-compositions)
  chart defines them, and
  [`workload-identity-infrastructure.yaml.tmpl`](../../core/templates/infrastructure/azure/workload-identity-infrastructure.yaml.tmpl)
  passes it the names.
- With disaster recovery on, Crossplane creates Velero's identity and storage
  the same way, from
  [`disaster-recovery-infrastructure.yaml.tmpl`](../../core/templates/infrastructure/azure/disaster-recovery-infrastructure.yaml.tmpl).
- [`CreateOIDCProvider`](create_oidc_provider.go) generates the discovery and
  JWKS documents, uploads them to a container in that storage account, and
  checks that they can be read publicly.

> [!CAUTION]
> Don't just replace the signing key of a running cluster: pods lose access to
> Azure as soon as their tokens are signed with a key Entra ID doesn't know. The
> new public key has to be in the JWKS document first. Follow the
> [key rotation steps](https://azure.github.io/azure-workload-identity/docs/topics/self-managed-clusters/service-account-key-rotation.html).
