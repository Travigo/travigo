# SOPS secrets

Static third-party and service credentials live in the encrypted file at the
repository root, `secrets.sops.yaml`. The file is encrypted to the age
recipient in `.sops.yaml`; only ciphertext is stored in Git and copied into the
container image during its build.

When a service needs static credentials, Travigo decrypts `secrets.sops.yaml`
with the age identity mounted at `/var/run/secrets/sops/keys.txt` in
Kubernetes. Local runs use the identity at `~/.config/sops/age/keys.txt` by
default. The consumer chart mounts the age identity for both events and
notifications, including the Firebase service account used by notifications.

## Install the age identity in Kubernetes

Before deploying the application charts, create the `travigo-sops-age-key`
Secret in the same namespace (currently `default`) using the private identity
file that matches the public recipient in `.sops.yaml`:

```sh
kubectl -n default create secret generic travigo-sops-age-key \
  --from-file=keys.txt="$HOME/.config/sops/age/keys.txt" \
  --dry-run=client -o yaml | kubectl apply -f -
```

Keep the private `AGE-SECRET-KEY-...` identity out of the repository. The
`# public key:` comment in an age key file is only the recipient; it cannot
decrypt the SOPS file. No Helm release is needed for the encrypted file; it is
already in the image.

## Edit the encrypted file

Install the SOPS CLI and use the matching local identity to edit the file:

```sh
SOPS_AGE_KEY_FILE="$HOME/.config/sops/age/keys.txt" \
  sops edit secrets.sops.yaml
```

Keep values as YAML strings and use the nested secret paths referenced by the
application. Commit and deploy the newly built image after changing this file.

The migrated values are provider API keys and client IDs, Network Rail and
National Rail credentials, Darwin STOMP credentials, LINX Consist Kafka
credentials, the Firebase service account, the batch-runner auth token, and
developer API key peppers under `developerAPI.keyPeppers.<version>`. The Web
API chart's `developerAPI.keyPepperVersion` selects the active version; retain
older entries while keys issued with those versions remain valid. The SOPS
document uses a quoted map key such as `"1"` beneath `developerAPI.keyPeppers`.
MongoDB, Redis, and Elasticsearch credentials remain Kubernetes Secret
references and environment-based runtime configuration. Auth0 domain and
audience remain ordinary configuration.
