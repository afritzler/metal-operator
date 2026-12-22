# BMCs

The BMC Custom Resource Definition (CRD) represents a Baseboard Management Controller.
It manages and monitors the state of BMC devices. An external orchestrator creates [`Server`](servers.md) resources.
A Server can reference a BMC through `spec.bmcRef` or configure BMC access directly through `spec.bmc`.

## Example BMC Resources

### Manual BMC configuration

For directly managed BMCs, specify the network address inline through `spec.access` and provide credentials through `spec.bmcSecretRef`. Create the BMC and BMCSecret resources explicitly.

See [BMCSecrets](bmcsecrets.md) for credential configuration.

```yaml
apiVersion: metal.ironcore.dev/v1alpha1
kind: BMC
metadata:
  name: my-bmc-inline
spec:
  access:
    macAddress: "00:1A:2B:3C:4D:5E"
    ip: "192.168.100.10"
  bmcSecretRef:
    name: my-bmc-secret
  protocol:
    name: Redfish
    port: 8000
  consoleProtocol:
    name: SSH
    port: 22
```

## Usage

The BMC CRD is essential for managing and monitoring BMC devices. It is used to:

- **Reconcile BMC State**: Continuously monitor the BMC's status and update its state.
- **Provide BMC Access**: Supply connection and credential information that [`Server`](servers.md) resources can reference.
- **Automate Hardware Management**: Enable automated power control, firmware updates, and health monitoring of physical servers through the BMC.

## Reconciliation Process

The `BMCReconciler` is a controller that processes BMC resources to:

1. **Access BMC Device**: Uses `access`, along with `bmcSecretRef`, to establish a connection
with the BMC using the specified `protocol`.

2. **Retrieve BMC Information**: Gathers details such as manufacturer, model, serial number, firmware version, and 
power state.

3. **Update BMCStatus**: Populates the `status` field of the BMC resource with the retrieved information.

An external orchestrator creates and owns `Server` resources. The `BMCReconciler` does not create, update, or delete
them.
