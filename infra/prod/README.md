# Production (issues #75, #76)

Terraform for the production GCP project, which is separate from the one CI
uses. Agents write it; the owner applies it.

So far it holds the database backups (#76): the bucket, and the `gembo-vm`
service account that can add to it. The VM, its address, its secrets and the way
in are #75, which adds them here and runs the VM as that account.

## Apply

You need the production project, with billing enabled, and `gcloud` signed in.
The project's ID goes in no file of this repository.

```bash
terraform init
```

```bash
terraform apply -var="project_id=$PROJECT_ID"
```

## Test

```bash
terraform init -backend=false && terraform test
```

## Runbook

Deploying a version, rolling back, backups and restore:
[`backend/deployments/release/README.md`](../../backend/deployments/release/README.md).

### Before stopping the VM

1. See that no position is open:

   ```bash
   gembo positions list -status pending,opening,open,partially_open,closing
   ```

2. On the VM, take a backup, and see that it says `uploaded`:

   ```bash
   sudo /opt/gembo/current/compose.sh run --rm backup once
   ```

3. Stop the VM. The commands come with #75.
