FROM gcr.io/distroless/static-debian13:nonroot

WORKDIR /

COPY --chmod=0755 ./travigo /travigo
COPY ./data /data
COPY ./secrets.sops.yaml /secrets.sops.yaml

ENTRYPOINT ["/travigo"]
