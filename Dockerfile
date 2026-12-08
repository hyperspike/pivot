FROM alpine:3.25.0 AS ca

RUN apk upgrade --no-cache \
	&& apk add --no-cache ca-certificates=20261020-r0 zip=3.0-r13 tzdata=2026f-r0 \
	&& addgroup -S pivot -g 9911 && adduser -S pivot -G pivot -u 9911

WORKDIR /usr/share/zoneinfo

RUN zip -r -0 /zoneinfo.zip .

FROM scratch

ENV ZONEINFO=/zoneinfo.zip
COPY --from=ca /zoneinfo.zip /

COPY --from=ca /etc/group  /etc/group
COPY --from=ca /etc/passwd /etc/passwd
COPY --from=ca /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY ./pivot /pivot

USER 9911:9911
ENTRYPOINT ["/pivot"]
