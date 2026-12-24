# The digest covers amd64 and arm64.
FROM python:3.14-slim@sha256:6d1ef73b35eb9aa9e2e268517bc82e2e8ec7a74dbac397b46c70b020331084d0 AS base
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1
WORKDIR /app
COPY requirements*.txt ./
ENTRYPOINT ["python", "-m"]
EXPOSE 8000

# Monthly training. scikit-learn and SciPy stay out of the service.
FROM base AS train
RUN pip install --no-cache-dir -r requirements-train.txt && pip uninstall -y pip \
    # A new volume takes its owner from this directory.
    && install -d -o 10001 -g 10001 /models
COPY trafficforecast trafficforecast
USER 10001:10001
CMD ["trafficforecast.train", "--data", "/data", "--models", "/models"]

FROM base AS service
# pip is not needed at runtime and brings its own CVEs.
RUN pip install --no-cache-dir -r requirements.txt && pip uninstall -y pip
COPY trafficforecast trafficforecast
USER 10001:10001
CMD ["trafficforecast.shop", "--data", "/data", "--models", "/models"]

# The service with the snapshot and the promoted models inside: nothing to mount, no access to the
# internet, and an image rollback is a model rollback.
FROM service AS bundle
COPY data /data
COPY models /models
