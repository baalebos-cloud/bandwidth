# syntax=docker/dockerfile:1
FROM python:3.12-slim
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1
WORKDIR /app
COPY requirements.txt ./
RUN pip install --no-cache-dir -r requirements.txt
COPY train.py app.py ./
# Train at build time so the model artifact always matches the pinned
# scikit-learn in this image. Training data is synthetic and seeded, so
# the result is reproducible (see train.py).
RUN python train.py > /tmp/train.log && tail -n 3 /tmp/train.log
RUN useradd --system --create-home app
USER app
EXPOSE 8082
HEALTHCHECK --interval=5s --timeout=3s --retries=20 CMD python -c "import urllib.request,sys; sys.exit(0 if urllib.request.urlopen('http://127.0.0.1:8082/health', timeout=2).status == 200 else 1)"
CMD ["gunicorn", "--preload", "--bind", "0.0.0.0:8082", "--workers", "2", "--timeout", "10", "app:app"]
