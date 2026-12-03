# PostgreSQL Users and Databases

`PostgreSQLUser` is one application's login on a PostgreSQL server, with its permissions, and
`PostgreSQLDatabase` is one database on it. Both act inside PostgreSQL through provider-sql, so they
work the same on every backend. Their parent is a `PostgreSQLCluster` or today's
`PostgreSQLInstance`, and they are installed with either.

## Versions

Both kinds serve `v1alpha1`, today's API, and `v1alpha2`, the Portable Data Service APIs, from one
CRD each. Kubernetes stores `v1alpha2`, and the conversion webhook in the platform-apis chart
translates between the two, so a manifest written for `v1alpha1` still applies.

| `v1alpha1`         | `v1alpha2`                                             |
| ------------------ | ------------------------------------------------------ |
| `instanceRef.name` | `clusterRef.name` with `kind: PostgreSQLInstance`      |
| (none)             | `clusterRef` without `kind`, naming a cluster          |
| (none)             | `clusterRef.namespace`, a cluster in another namespace |
| (none)             | `secretName`, on a user                                |

*How each version names the parent.*

The `v1alpha1` form of an object keeps the fields only `v1alpha2` has in the annotation
`database.entigo.com/v1alpha2-fields`, and they are restored from it. A `v1alpha1` edit that changes
`instanceRef` names a new `PostgreSQLInstance`; the function refuses to move an object off the
cluster it lives in.

An object whose `clusterRef.kind` is `PostgreSQLInstance` keeps today's behaviour, Secret name and
resources. `kind` can be removed once, when the parent moves to a `PostgreSQLCluster` of the same
name, and then the object takes the cluster's behaviour.

An upgrade from today's chart replaces the two Compositions: a Composition's type cannot change,
and Crossplane keeps an existing object on the Composition of the name it was created with, so the
webhook deletes each Composition that still composes `v1alpha1` when it starts, and the package
creates it again for `v1alpha2`. In between, the objects fail to reconcile, and what they composed
stays as it is.

The CRD calls the webhook through the Service `platform-apis-conversion`, on port 9443, which EKS
admits from its control plane to the nodes. Crossplane rewrites the
XRDs from this package, so the Kyverno policy `platform-apis-conversion-ca` writes the webhook's CA
and namespace into them on every write, and the webhook writes them once it starts. Without the
webhook, no `v1alpha1` request and no read of an object stored before the upgrade succeeds.

The upgrade is one-way. Deploying an older chart afterwards removes the webhook, but Kubernetes
refuses to drop `v1alpha2` from a CRD whose `status.storedVersions` lists it, so Crossplane cannot
apply the older package's definition, the CRDs keep calling the missing Service, and every request
for either kind fails with `service "platform-apis-conversion" not found`. Going back takes, for
each CRD:

1. Set `spec.conversion.strategy` to `None` and make `v1alpha1` the storage version, so requests
   succeed without the webhook.
2. Rewrite each object as `v1alpha1`, which needs `spec.instanceRef` again, or delete it.
3. Set `status.storedVersions` to `[v1alpha1]`; Crossplane then applies the older definition.

## On a PostgreSQLCluster

```yaml
---
apiVersion: database.entigo.com/v1alpha2
kind: PostgreSQLUser
metadata:
  name: orders-app
  namespace: shop
spec:
  clusterRef:
    name: orders-db
    namespace: data                    # unset, this namespace
  grant:
    roles:
    - reporting
---
apiVersion: database.entigo.com/v1alpha2
kind: PostgreSQLDatabase
metadata:
  name: orders
  namespace: shop
spec:
  clusterRef:
    name: orders-db
    namespace: data
  owner: orders-app                    # a PostgreSQLUser's role, in this namespace
```

*A user and a database on a cluster in another namespace of the same Zone.*

Each object composes its own provider-sql `ProviderConfig` from the cluster's admin Secret, and
waits until the cluster is ready and the Secret holds a password; an observed cluster's Secret has
none until its owner writes one. A `Usage` keeps the `ProviderConfig` until the last provider-sql
resource that drops something in PostgreSQL through it is gone: the user's Role, or the database's
Grant and each extension.

A cluster in another namespace is followed only when both namespaces carry the same
`tenancy.entigo.com/zone` label; otherwise the object creates nothing and reports
`CloudAccepted: False`. A namespaced `ProviderConfig` reads Secrets only in its own namespace, so an
object in another namespace keeps a copy of the cluster's admin Secret in its own namespace. The
Zone is the boundary either way: a user object can grant its role any role, the admin's included.

A user's connection Secret is `secretName`, or `<cluster>-<user>`, with the keys `endpoint`,
`port`, `username` and `password`. A name that another object's Secret holds is refused, and
`status.connectionSecret` names the Secret in use.

A database's owner is a `PostgreSQLUser` of the same cluster in the database's namespace. The
database grants its owner role to the cluster's admin user, so that the admin can manage it.

Each object holds a `Usage` of its cluster, so the cluster is not deleted while a user or database
in it exists (principle 14): deleting the cluster is refused with the object named, and Crossplane
deletes the cluster once the last of them is gone. A server-side dry run of the deletion counts as
an attempt too.
