# TRIM

TRIM is an industry-standard command that operating systems use to tell a storage device which blocks no longer hold data, for example after you delete a file. It is a standard space-reclamation mechanism that lets a storage system stop keeping data that the application has already deleted.

Amazon EBS volumes appear to Nitro-based Amazon EC2 instances as Non-Volatile Memory Express (NVMe) block devices. On NVMe devices, the operating system sends TRIM as a deallocate request, part of the standard NVMe command set, so Amazon EBS accepts TRIM through the same interface as any NVMe SSD.

When your operating system issues TRIM for unused blocks, snapshots that you take afterward exclude those blocks. This reduces snapshot size and snapshot storage cost. On gp3a and io2a volumes, trimmed blocks also no longer count toward the storage you pay for.

Amazon EBS tells your Amazon EC2 instance's operating system whether a volume supports TRIM when the volume attaches, as part of the NVMe device capabilities that the volume reports to the guest. Amazon EBS uses two volume properties to control TRIM and to report whether an attached volume is enabled to accept TRIM commands:

- `TrimOnAttach` is a settable, volume-level property that specifies whether the volume reports TRIM support to the operating system when the volume is attached to an Amazon EC2 instance. Amazon EBS applies this intent only when the volume attaches to an Amazon EC2 instance. `TrimOnAttach` is enabled by default on gp3a and io2a volumes, and disabled by default on other volume types.
- `TrimState` is a read-only, per-attachment property that shows whether an attached volume is enabled to accept TRIM commands, based on what was advertised to the guest operating system when the volume attached.

On Linux nodes, a volume that was attached with `TrimOnAttach` enabled has a `DISC-MAX` that isn't zero:

```sh
kubectl exec -n kube-system <ebs-csi-node pod> -c ebs-plugin -- lsblk -d -o NAME,SERIAL,DISC-MAX
```

On Linux nodes with node metrics enabled (`node.enableMetrics`), [`aws_ebs_csi_trim_ops_total`](metrics.md) counts the TRIM operations that EBS completed for each volume.

## Online discard

With the `discard` mount option in the StorageClass `mountOptions`, the filesystem sends TRIM whenever it frees blocks (continuous TRIM). We recommend periodic TRIM for most workloads. Like reads and writes, TRIM commands use your volume's provisioned IOPS. With continuous TRIM, every file deletion sends a command right away. During heavy deletes, such as database compaction or log rotation, these commands compete with your application, which can reduce available IOPS and increase latency. Running TRIM on a schedule, during a low-activity window and before your regular snapshot, avoids this and still leaves deleted data out of the snapshots you take afterward.

## Periodic trimming

By default, the node plugin on Linux nodes runs `fstrim` on the read-write filesystems of the volumes that it stages every [`--fstrim-interval`](options.md). Each node starts at a random time within the interval, so that nodes don't all trim at once. The node plugin skips volumes that were attached with `TrimOnAttach` disabled, and doesn't trim on Windows nodes, because Windows sends TRIM itself.

- On a large volume with fragmented free space, a trim can take a significant amount of time.
- If a volume is unstaged during a trim, the node plugin stops the trim so that the volume can be unmounted.
- At startup, the node plugin logs the time of its first pass. For each filesystem that it trims, it logs `Trimmed filesystem` with the staging path and how long the trim took.

To change the interval, set `--fstrim-interval` (`node.fstrimInterval` when using the Helm chart) to a duration such as `168h`. To turn periodic trimming off, set it to `0s`.
