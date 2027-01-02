# A proxy with a user and password

`spec.proxy` of the ClusterConfig is the proxy of all that downloads in the cluster: the operator, the Jobs that put
`virtctl` and `cilium` on the nodes, and CDI's imports of disk images. It can have a user and password
(`http://user:password@proxy.example.com:3128`), and all of these work with it.

**They are no secret in the cluster.** They stand in clear in:

| Where | Who can read it |
|---|---|
| the ClusterConfig | who may read ClusterConfigs |
| the Jobs in `k4all-operator-system` and their pods, until some minutes after their end | who may read Jobs or pods there, the ClusterRole `view` too |
| the CDI resource, with Virtualization on | who may read it |
| the `CDIConfig`, with Virtualization on | **every account of the cluster, the ServiceAccount of any pod too** |
| the pods that import a disk image, in the namespace of the disk | who may read pods there |

The component `cdi` says so in the ReleaseManifest while its proxy has a user and password. They are in no log, no
Event and no error message of the operator: these name the proxy's host only.

So give the proxy a user that is for this cluster alone and can do nothing else, or let the proxy know the cluster by
its addresses, without a password. An `HTTPProxy` and an `HTTPSProxy` that somebody writes by hand into
`spec.config.importProxy` of the CDI resource stay as they are: so the imports can have a proxy of their own.

The proxy is not for the machines. One that waits in Cloister and is installed by a `NodeJoinRequest` gets none: it
[needs a direct way to the registry](node-join-request.md#a-machine-that-waits-in-cloister) of the OS image.
