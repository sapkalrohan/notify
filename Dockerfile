# notify: one Go program and nothing else. It is built and tested first (see README.md), then packed here.
FROM scratch
COPY notify /notify
USER 10002:10002
EXPOSE 5261 5262
ENTRYPOINT ["/notify"]
CMD ["serve"]
