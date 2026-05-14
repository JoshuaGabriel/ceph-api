
Boot up ceph-api


```
log:
  json: false
  level: info
api:
  httpPort: 9969
  grpcPort: 9969
  secure: false
  grpcReflection: true
  accessLog: true
rados:
  user: "admin"
  userKeyring: ""
  monHost: ""
  radosTimeout: 10s
auth:
  accessTokenLifespan: 15m
  refreshTokenLifespan: 24h
  clientID: ceph-api
  issuer: <ENDPOINT> # example format http://192.168.1.103:9969
app:
  createAdmin: true
  adminUsername: admin          # default admin credentials are admin/password
  adminPassword: password
  bcryptPwdCost: 10
```

save this to a file and start ceph-api

```
./ceph-api serve --config c.yaml
```

Login with default admin user above

```
curl -X POST -u "ceph-api:yoursecretpass" \
-d "grant_type=password&username=admin&password=password" \
http://localhost:9969/api/oauth/token
```

It will output an access_token that we will need to create our first user, for demo purposes we can capture it as so:

```
JWT=$(curl -X POST -u "ceph-api:yoursecretpass" -d "grant_type=password&username=admin&password=password" http://localhost:9969/api/oauth/token | jq -r .access_token)
```

To create our first API key, we can do

```
ceph-api auth api-key create \
  --endpoint http://localhost:9969 \
  --token "$JWT" \
  --name github-actions-config \
  --description "CI key for GitOps config management" \
  --scope config-opt:read \
  --scope config-opt:create \
  --scope config-opt:update \
  --scope config-opt:delete
```

The output of this command will be our CEPH_API_KEY in the following steps:
```
CEPH_API_KEY=aaaaaaaaaaaaaaaaaaa
CEPH_API_URL=http://localhost:9969
```

Export the current monitor config into a JSON file and commit it:

```
curl -fSs "$CEPH_API_URL/api/v1/cluster/config/dump" \
  -H "Authorization: Bearer $CEPH_API_KEY" \
  > ceph-config.json
```


you can edit this ceph-config.json


and you can use this command to apply your changes

```
jq '{desired: ., dry_run: false}' ceph-config.json | \
  curl -fSs -X POST "$CEPH_API_URL/api/v1/cluster/config/apply" \
    -H "Authorization: Bearer $CEPH_API_KEY" \
    -H "Content-Type: application/json" \
    -d @-
```
