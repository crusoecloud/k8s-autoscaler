# Cluster Autoscaler for Crusoe Cloud

The Crusoe Cloud Provider implementation scales nodes on different pools
attached to a Crusoe Managed Kubernetes (CMK) cluster.

## Deployment

### As an add-on

When creating the CMK cluster, specify the `cluster-autoscaler` add-on.

Nodepool size constraints come from one of two places, depending on the nodepool's
generation (`node_pool_generation` in the Crusoe Cloud API):

- **v2 nodepools:** only the nodepool's `autoscaling_config` in the Crusoe Cloud API
  (`enabled`, `min_node_size`, `max_node_size`), set when the nodepool is created or
  updated.
- **v1 nodepools:** only a command line argument of the form
  `--nodes=<min>:<max>:<nodepool>` on the `cluster-autoscaler` deployment (created in the
  `crusoe-system` namespace), where `<nodepool>` is the name of the nodepool.

There is no fallback between the two:

1. A v2 nodepool with an enabled `autoscaling_config` is autoscaled within its bounds.
   Bounds of `[0, 0]` are valid and keep the nodepool at zero nodes.
2. A v2 nodepool whose `autoscaling_config` is disabled or absent is not autoscaled.
3. A `--nodes` argument for a v2 nodepool is ignored, and an error is logged. Set the
   bounds in the nodepool's `autoscaling_config` instead.
4. A v1 nodepool is autoscaled within its `--nodes` bounds if it is listed in a `--nodes`
   argument, and is not autoscaled otherwise. The API does not accept an
   `autoscaling_config` for v1 nodepools.

The autoscaler re-reads each nodepool on every loop, so changes to its `autoscaling_config`
or a migration from v1 to v2 take effect without restarting the autoscaler. When a v1
nodepool listed in a `--nodes` argument migrates to v2, it is autoscaled within its
`autoscaling_config` bounds if enabled, and stops being autoscaled otherwise. A v2 nodepool
whose enabled `autoscaling_config` has invalid bounds (for example, `min_node_size` above
`max_node_size`) is not autoscaled, and a warning is logged.

Per-nodepool `autoscaling_config` is only applicable when a supported cluster autoscaler
version is installed in the cluster. Older versions ignore `autoscaling_config` and manage
only the nodepools listed in a `--nodes` argument, v1 or v2.

**Breaking changes:**

- Older versions autoscaled v2 nodepools within their `--nodes` bounds. A v2 nodepool now
  needs an enabled `autoscaling_config`; set it before upgrading, or the nodepool stops
  being autoscaled.
- Older versions applied default bounds (min=1, max=254) to nodepools that were not listed
  in a `--nodes` argument, so the autoscaler could scale nodepools the user never
  configured. A nodepool that is neither a v2 nodepool with an enabled
  `autoscaling_config` nor a v1 nodepool listed in a `--nodes` argument is no longer
  scaled up or down.

### In-cluster

Edit [`examples/cluster-autoscaler.yaml`](./examples/cluster-autoscaler.yaml) to configure
nodepool constraints as above (`autoscaling_config` for v2 nodepools, the `--nodes` command
line argument for v1 nodepools) and deploy using kubectl:

```console
kubectl apply -f examples/cluster-autoscaler.yaml
```

## Configuration

Cluster Autoscaler can be configured with 2 options
### Config file
a config file can be passed with the `--cloud-config` flag.  
here is the corresponding JSON schema:
* `project_id`: Crusoe Project Id
* `cluster_id`: CMK Cluster Id
* `access_key`: API Access Key used to manage associated Crusoe resources
* `secret_key`: API Secret Key used to manage associated Crusoe resources
* `client_id`: service account client id, see [Authentication](#authentication)
* `client_secret`: service account client secret
* `token_url`: OAuth2 token endpoint, must be `https`. Defaults to production
* `audience`: OAuth2 audience. Defaults to production
* `api_endpoint`: URL to contact Crusoe cloud, defaults to `https://api.crusoecloud.com/v1alpha5`

### Env variables

The values expected by the autoscaler can also be passed as environment variables:

- `CRUSOE_PROJECT_ID`
- `CRUSOE_CLUSTER_ID`
- `CRUSOE_ACCESS_KEY`
- `CRUSOE_SECRET_KEY`
- `CRUSOE_CLIENT_ID`
- `CRUSOE_CLIENT_SECRET`
- `CRUSOE_TOKEN_URL`
- `CRUSOE_AUDIENCE`
- `CRUSOE_API_ENDPOINT`

Note that these values are set in the example manifest file from a Kubernetes secret
that should be available in a deployed CMK cluster. An example of the secret is also
provided in the examples/ directory.

### Authentication

The autoscaler authenticates to the Crusoe API with a service account, with HMAC access
keys as a fallback:

- **Service account and HMAC keys set:** every request uses the service account first. The
  autoscaler retries a request with the HMAC keys only if the service account is rejected
  with a 401 or 403, from the API or from the token endpoint. Network errors, timeouts and
  5xx responses, including a token endpoint outage, are not retried with the HMAC keys.
  Each fallback is logged and counted in the
  `cluster_autoscaler_crusoe_auth_fallback_total` metric, labelled by `source` (`api` or
  `token`) and `status`, and every series is exported at zero. When the metric stays at zero
  on a cluster that has a service account, the HMAC keys are no longer used.
  A 403 from the API can mean the service account lacks one permission, so the HMAC keys
  then succeed where the service account should have: check the `status` label before
  removing the HMAC keys.
  If the token endpoint rejects the service account with a 401, the autoscaler skips the
  service account for one minute, to avoid sending a failing token request on every call.
  A 403 from the token endpoint is not treated as a rejection.
- **Service account only:** requests use the service account, with no fallback.
- **HMAC keys only:** requests use the HMAC keys.

The service account needs both `CRUSOE_CLIENT_ID` and `CRUSOE_CLIENT_SECRET`. If only one is
set, it is ignored and a warning is logged. The autoscaler exits at startup if no complete
credential set is configured.
