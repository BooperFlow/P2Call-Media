# Образ собирается из уже готовых и проверенных файлов: внутри только сама программа.
FROM scratch
ARG TARGETARCH
ARG TARGETVARIANT
COPY dist/p2call-media-linux-${TARGETARCH}${TARGETVARIANT} /p2call-media
COPY --chown=47800:47800 .github/empty /data
USER 47800:47800
VOLUME /data
ENV P2CALL_MEDIA_DIR=/data
HEALTHCHECK --interval=1m --timeout=5s --start-period=10s CMD ["/p2call-media", "health"]
ENTRYPOINT ["/p2call-media"]
CMD ["serve"]
