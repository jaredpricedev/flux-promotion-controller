FROM python:3.13-alpine
WORKDIR /srv
COPY payments.py ./
ARG VERSION
RUN test -n "$VERSION" && printf '%s' "$VERSION" > /srv/version
LABEL org.opencontainers.image.version=$VERSION
USER 65532:65532
EXPOSE 8080
CMD ["python3", "-Bu", "payments.py"]
