# Concepts

This section provides an overview of the key concepts in the Metal Operator API, detailing the primary resources and 
their relationships. Each concept is linked to its respective documentation for further reading.

- [**Endpoint**](/concepts/endpoints) (deprecated): Represents devices on the out-of-band management network, identified by MAC and IP addresses. Use inline `BMC.spec.access` for new resources.
- [**BMC**](/concepts/bmcs): Models Baseboard Management Controllers (BMCs), allowing interaction with server hardware.
- [**BMCSecret**](/concepts/bmcsecrets): Securely stores credentials required to access BMCs.
- [**Server**](/concepts/servers): Represents physical servers, managing their state, power, and configurations.
- [**ServerClaim**](/concepts/serverclaims): Allows users to reserve servers by specifying desired configurations and boot images.
- [**ServerBootConfiguration**](/concepts/serverbootconfigurations): Signals the need to prepare the boot environment for a server.
