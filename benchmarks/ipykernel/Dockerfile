# ipykernel at a fixed recent commit, to look for flaky tests in current code.
# Build from the repo root: docker build -t flakehunt-ipykernel benchmarks/ipykernel
FROM python:3.12-slim

COPY requirements.txt /tmp/requirements.txt
RUN pip install --no-cache-dir -r /tmp/requirements.txt

# which ipykernel to test. Defaults to upstream at a fixed commit; point it at
# a fork's commit to check a fix, e.g.
#   --build-arg IPYKERNEL=https://github.com/<you>/ipykernel/archive/<commit>.tar.gz
ARG IPYKERNEL=https://github.com/ipython/ipykernel/archive/7940a0972ab7c1521eb652e5cd8ea36d31d144d4.tar.gz

WORKDIR /app
ADD ${IPYKERNEL} /tmp/ipykernel.tar.gz
RUN tar xzf /tmp/ipykernel.tar.gz --strip-components=1 && rm /tmp/ipykernel.tar.gz \
    && pip install --no-cache-dir --no-deps . \
    && python -m ipykernel install --sys-prefix

# their tests use @pytest.mark.flaky and run with --strict-markers, so the marker
# has to be registered even though the plugin isn't installed
ENV PYTEST_ADDOPTS="-o markers=flaky"

# flakehunt supplies the full pytest command per trial.
CMD ["pytest", "-q"]
