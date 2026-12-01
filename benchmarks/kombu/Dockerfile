# kombu (the messaging library under Celery) at a fixed recent commit, with only
# its Redis integration tests. Those are the ones kombu reruns up to 5 times in CI.
# Build from the repo root: docker build -t flakehunt-kombu benchmarks/kombu
FROM python:3.12-slim

COPY requirements.txt /tmp/requirements.txt
RUN pip install --no-cache-dir -r /tmp/requirements.txt

# which kombu to test. Point it at a fork's commit to check a fix, e.g.
#   --build-arg KOMBU=https://github.com/<you>/kombu/archive/<commit>.tar.gz
ARG KOMBU=https://github.com/celery/kombu/archive/ffccd1ce16374bf58ea293b191340e737e07da4d.tar.gz

WORKDIR /app
ADD ${KOMBU} /tmp/kombu.tar.gz
# the other brokers' test files import their clients (boto3, pymongo...) when
# pytest collects them, so they're removed instead of installing every client
RUN tar xzf /tmp/kombu.tar.gz --strip-components=1 && rm /tmp/kombu.tar.gz \
    && pip install --no-cache-dir --no-deps . \
    && find t/integration -maxdepth 1 -name 'test_*.py' ! -name 'test_redis*.py' -delete

# testpaths points pytest at the integration tests instead of the unit tests,
# and -E redis is kombu's own option for picking one broker. flaky is their
# rerun marker: the plugin isn't installed so nothing gets retried, and
# registering it stops pytest warning about it on every test
ENV PYTEST_ADDOPTS="-o testpaths=t/integration -E redis -o markers=flaky"

# flakehunt supplies the full pytest command per trial.
CMD ["pytest", "-q"]
