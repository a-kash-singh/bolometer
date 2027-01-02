# Google Cloud Storage Setup

> **Experimental:** tested against a fake storage server, not yet on a real
> Google Cloud project. Please open an issue if something does not work.

On GKE, Bolometer uploads to Cloud Storage with Workload Identity. There are no
keys to create or store.

## 1. Allow the operator to write to the bucket

The cluster needs Workload Identity Federation for GKE. It is always on for
Autopilot clusters.

```bash
PROJECT_ID=my-project
PROJECT_NUMBER=$(gcloud projects describe "$PROJECT_ID" --format='value(projectNumber)')
BUCKET=my-profiling-bucket

gcloud storage buckets add-iam-policy-binding "gs://$BUCKET" \
  --role=roles/storage.objectCreator \
  --member="principal://iam.googleapis.com/projects/$PROJECT_NUMBER/locations/global/workloadIdentityPools/$PROJECT_ID.svc.id.goog/subject/ns/bolometer-system/sa/bolometer"
```

`roles/storage.objectCreator` can add objects, but not read or delete them.

## 2. Install the operator

```bash
helm repo add bolometer https://a-kash-singh.github.io/bolometer
helm install bolometer bolometer/bolometer -n bolometer-system --create-namespace
```

If you use a different namespace or service account name, change it in the
`--member` above too.

## 3. Use `gcsConfig`

Set `gcsConfig` instead of `s3Config`. Each ProfilingConfig has exactly one of
the two.

```yaml
apiVersion: bolometer.io/v1alpha1
kind: ProfilingConfig
metadata:
  name: my-app
  namespace: default
spec:
  selector:
    labelSelector:
      app: my-app
  thresholds:
    cpuThresholdPercent: 80
    memoryThresholdPercent: 90
  gcsConfig:
    bucket: my-profiling-bucket
    prefix: profiles
```

Object names and metadata are the same as in S3, see [S3_STRUCTURE.md](S3_STRUCTURE.md).

## Outside GKE

The operator uses Google's application default credentials, so a credentials
file works too: mount it and point `GOOGLE_APPLICATION_CREDENTIALS` to it. The
chart has no setting for this yet.

## Troubleshooting

Failed uploads are reported as events:

```bash
kubectl describe profilingconfig my-app -n default
```

- `could not find default credentials`: the pod is not on GKE, or Workload
  Identity is off for the cluster or node pool.
- `status 403`: the binding in step 1 is missing, or names another namespace or
  service account.
- `status 404`: the bucket does not exist.
