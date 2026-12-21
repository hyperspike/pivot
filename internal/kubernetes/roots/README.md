# ACME roots

The roots the certificates of the ACME servers pivot knows chain to. With
`--acme-email`, Argo CD trusts them for `--remote` and for the forge's
in-cluster host; see [DNS and TLS](../../../docs/dns-and-tls.md#why-argo-cd-is-given-the-acme-servers-roots).

| File | Server | Roots | SHA-256 fingerprint | Expires |
|---|---|---|---|---|
| `letsencrypt.pem` | `https://acme-v02.api.letsencrypt.org/directory` | ISRG Root X1 | `96:BC:EC:06:26:49:76:F3:74:60:77:9A:CF:28:C5:A7:CF:E8:A3:C0:AA:E1:1A:8F:FC:EE:05:C0:BD:DF:08:C6` | 2035-06-04 |
| | | ISRG Root X2 | `69:72:9B:8E:15:A8:6E:FC:17:7A:57:AF:B7:17:1D:FC:64:AD:D2:8C:2F:CA:8C:F1:50:7E:34:45:3C:CB:14:70` | 2040-09-17 |
| `letsencrypt-staging.pem` | `https://acme-staging-v02.api.letsencrypt.org/directory` | (STAGING) Pretend Pear X1 | `E7:05:70:A9:89:F8:56:5A:AB:DF:7C:AE:27:AB:D1:62:18:72:D6:A3:F8:11:E3:FE:F2:7E:3D:BA:02:91:21:98` | 2035-06-04 |
| | | (STAGING) Bogus Broccoli X2 | `9B:2A:33:9F:E6:A3:E8:55:85:C4:CD:75:53:6C:B8:C1:CF:7C:D6:03:B9:A6:4B:EC:25:21:85:8A:E4:8D:A8:5D` | 2040-09-17 |

They're from <https://letsencrypt.org/certificates/> (`isrgrootx1.pem`,
`isrg-root-x2.pem`, `staging/letsencrypt-stg-root-x1.pem`,
`staging/letsencrypt-stg-root-x2.pem`). Check a file with:

```sh
openssl crl2pkcs7 -nocrl -certfile internal/kubernetes/roots/<file>.pem |
  openssl pkcs7 -print_certs -noout
for c in $(csplit -sz -f /tmp/root- internal/kubernetes/roots/<file>.pem '/BEGIN/' '{*}'; ls /tmp/root-*); do
  openssl x509 -in "$c" -noout -subject -fingerprint -sha256
done
```

Let's Encrypt's default chains end at ISRG Root X1, and its newer roots, Root
YE and Root YR, are cross-signed by X2 and X1. Add them here once Let's
Encrypt serves chains that end at them by default.
