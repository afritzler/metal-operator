# Metal-Operator Architectural Description

The **metal-operator** is a Kubernetes operator designed to manage bare metal servers within a Kubernetes environment. 
It automates the provisioning, configuration, and lifecycle management of physical servers by integrating them into 
Kubernetes using Custom Resource Definitions (CRDs) and controllers. The architecture promotes modularity, scalability, 
and flexibility, enabling seamless integration with various boot mechanisms and provisioning tools.

## Architectural Diagram

```mermaid
flowchart LR
    BMCReconciler -- Manages --> BMC
    BMCReconciler -- Uses --> BMCSecret
    ExternalOrchestrator -- Creates --> Server

    ServerReconciler -- Manages state/Power --> Server
    ServerReconciler -- Waits for --> ServerBootConfiguration
    
    ServerClaimReconciler -- Manages --> ServerClaim
    ServerClaim -- References --> Server
    ServerClaimReconciler -- Creates --> ServerBootConfiguration

    BootOperator -- Watches --> ServerBootConfiguration
    BootOperator -- Prepares --> BootEnvironment
    BootOperator -- Updates --> ServerBootConfiguration

    classDef operator fill:#9575cd, stroke:#000, stroke-width:2px, color:#000;
    classDef crd fill:#4db6ac, stroke:#000, stroke-width:2px, color:#000;
    classDef external fill:#f48fb1, stroke:#000, stroke-width:2px, color:#000;

    class BMCReconciler,ServerReconciler,ServerClaimReconciler operator;
    class BMC,BMCSecret,Server,ServerClaim,ServerBootConfiguration crd;
    class BootOperator,ExternalOrchestrator external;
```

## Key Components

### 1. Custom Resource Definitions (CRDs)

- [**BMC**](concepts/bmcs.md): Models Baseboard Management Controllers (BMCs), allowing interaction with server hardware.
- [**BMCSecret**](concepts/bmcsecrets.md): Securely stores credentials required to access BMCs.
- [**Server**](concepts/servers.md): Represents physical servers, managing their state, power, and configurations.
- [**ServerClaim**](concepts/serverclaims.md): Allows users to reserve servers by specifying desired configurations and boot images.
- [**ServerBootConfiguration**](concepts/serverbootconfigurations.md): Signals the need to prepare the boot environment for a server.

### 2. Controllers

- **BMCReconciler**: Manages `BMC` resources by connecting to BMC devices using credentials from `BMCSecret`. It retrieves hardware information and updates the BMC status.

- **ServerReconciler**: Manages `Server` resources and their lifecycle states. It interacts with BMCs to collect hardware information, updating the server's status. It handles power management and transitions servers through various states (e.g., Available, Reserved).

- **ServerClaimReconciler**: Handles `ServerClaim` resources, allowing users to reserve servers. Upon creation of a `ServerClaim`, it allocates an available server, transitions it to the **Reserved** state, and creates a `ServerBootConfiguration`. When the claim is deleted, it releases the server, transitioning it to the **Cleanup** state for sanitization.


- **Boot Operator (External Component)**: Monitors `ServerBootConfiguration` resources to prepare the boot environment (e.g., configuring DHCP, PXE servers). Once the boot environment is ready, it updates the `ServerBootConfiguration` status to **Ready**.

## Workflow Summary

1. **BMC Initialization**:
    - Users create `BMC` and `BMCSecret` resources, with inline network access configured through `BMC.spec.access`.
    - The **BMCReconciler** connects to BMCs, gathers hardware details, and updates the BMC status.

2. **Server Registration and Initialization**:
    - An external orchestrator creates `Server` resources with either a BMC reference (`spec.bmcRef`) or inline BMC access (`spec.bmc`).
    - The **ServerReconciler** collects hardware information via the BMC, updates the `Server` status, and transitions the server directly to the **Available** state, ready to be claimed. It powers the server off when it is idle.

3. **Server Reservation and Boot Configuration**:
    - Users create `ServerClaim` resources to reserve servers, specifying desired OS images and ignition configurations.
    - The **ServerClaimReconciler** allocates servers, transitions them to the **Reserved** state, and creates `ServerBootConfiguration` resources.

4. **Boot Environment Preparation**:
    - External components (e.g., **boot-operator**) watch for `ServerBootConfiguration` resources and prepare the boot environment accordingly.
    - Once the environment is ready, they update the `ServerBootConfiguration` status to **Ready**.

5. **Server Power-On and Usage**:
    - The **ServerReconciler** detects the ready status and powers on the server.
    - The server boots using the specified image and ignition configuration.

6. **Cleanup and Maintenance**:
    - When a `ServerClaim` is deleted, the server transitions to the **Cleanup** state.
    - The **ServerReconciler** performs sanitization tasks (e.g., wiping disks, resetting configurations) before returning the server to the **Available** state.
    - Servers can be **Parked** for out-of-band day-2 operations (updates or repairs) driven by external components.

## Architectural Benefits

- **Modularity**: Separation of concerns allows for flexible integration with various boot mechanisms and provisioning tools (e.g., OpenStack Ironic, custom solutions).
- **Scalability**: Automates the management of large numbers of servers through Kubernetes CRDs and controllers.
- **Extensibility**: Supports customization through additional CRDs and operators, enabling adaptation to specific infrastructure needs.
- **Security**: Manages sensitive information like BMC credentials using Kubernetes Secrets and enforces access control via RBAC policies.
- **Automation**: Streamlines hardware provisioning, configuration, and lifecycle management, reducing manual intervention and potential errors.
