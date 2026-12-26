# Upgrade and uninstall

You can update the panel and upgrade nodes with one click in the panel, or run the install script again. By default, the uninstall script removes only the program and services, and keeps project containers and data.

## Update the panel

1. In the panel, click **Settings → About**.

2. If a new version is available, click **Update**, then click **Update panel** in the confirmation.

   <picture>
     <source media="(prefers-color-scheme: dark)" srcset="../assets/guide/update.en.dark.png">
     <img src="../assets/guide/update.en.png" alt="The About page showing an available version">
   </picture>

The panel downloads and verifies the new version, then restarts in place. The page is interrupted for a few seconds and reloads automatically. Project containers keep running.

If you have standby panels, update each of them separately. While the versions differ, a standby panel pauses syncing until both are on the same version.

You can also run the install command on the server again to update the panel. The port, data directory and other settings stay the same.

### Pre-releases

Pre-releases let you try changes before a stable release and may be unstable. By default, the panel doesn't update to pre-releases. To try one, set **Update channel** to **Pre-release** in **Settings → About**, then check for updates. Each panel has its own setting, so change standby panels separately.

Each node's update channel is chosen separately in the node's **Settings** and is **Stable** by default. While the panel runs a pre-release, only nodes set to **Pre-release** can be upgraded; the others stay on their stable version. Once the stable release with the same number is out, all nodes can be upgraded to it.

## Upgrade nodes

After the panel is updated, nodes on an older version show **Upgrade available** on the **Nodes** page.

1. In the sidebar of the panel, click **Nodes**.
2. Click **Upgrade all nodes**, then click **Upgrade all** in the confirmation.

Up to four independent nodes can upgrade at once. Nodes that share an entry point, private network, or replica dependency wait for related nodes to recover. Docker containers keep running, but a restart can briefly interrupt the node's built-in Caddy and cross-node connections. The **Nodes** page and the node's page show progress and why an upgrade was skipped.

To upgrade a single node, open the node's page, then click **Upgrade**.

## Start, stop and restart

Run these commands on the server as root:

| Command | Description |
| --- | --- |
| `nagi status` | Shows whether the nagi services are running |
| `nagi restart` | Restarts them |
| `nagi stop` | Stops them |
| `nagi start` | Starts them |

If the panel and a node are installed separately on the same server, the commands apply to both. To act on only one, add `server` (the panel) or `agent` (the node), for example `nagi restart agent`.

Project containers keep running after a stop, but domains and port mappings on that node are unavailable. If a container with failover is running on the node, `nagi stop` and `nagi restart` refuse to run so that two nodes don't run the same container at once. Switch the container to the other node in the panel first. They also refuse when they can't check, for example when the node isn't running normally. Add `--force` to skip the check, but both nodes may then write data at the same time.

These commands only support the service configuration written by the install script. If you changed the service file, or the system adds drop-in settings to services, `nagi start`, `nagi stop` and `nagi restart` refuse to run and list the differences. If the other nagi service on the server is running, its configuration is checked too. In these cases use `systemctl` directly. `systemctl` doesn't check failover, so first switch containers with failover to the other node in the panel.

## Uninstall

Panels and nodes use the same uninstall script. Before you uninstall a node, move or delete its containers in the panel.

Run this command as root on the server:

```bash
curl -fsSL https://github.com/SIPC/Nagi/releases/latest/download/uninstall.sh | sudo sh
```

The script removes the program and services, and keeps project containers and the Nagi data directory. Project files (container directories, under `/srv/nagi` by default) aren't deleted; the script lists where they are when it finishes. Docker isn't uninstalled.

To also remove the containers, networks and data directory managed by Nagi, append `-s -- --purge` to the command:

```bash
curl -fsSL https://github.com/SIPC/Nagi/releases/latest/download/uninstall.sh | sudo sh -s -- --purge
```

> **Warning**: Containers and data removed with `--purge` can't be recovered.
