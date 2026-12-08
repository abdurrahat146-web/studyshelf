# A small, self-hosted coding model, so AIKON needs no outside account, key, or phone
# verification. Runs on CPU, no GPU needed - that's why the model is small (1.5B).
FROM debian:bookworm-slim AS build
RUN apt-get update && apt-get install -y --no-install-recommends \
    git cmake build-essential ca-certificates curl && rm -rf /var/lib/apt/lists/*
RUN git clone --depth 1 https://github.com/ggml-org/llama.cpp /l
WORKDIR /l
RUN cmake -B build -DLLAMA_CURL=OFF -DBUILD_SHARED_LIBS=OFF -DGGML_NATIVE=OFF && \
    cmake --build build -j2 --config Release --target llama-server

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl libgomp1 && rm -rf /var/lib/apt/lists/*
COPY --from=build /l/build/bin/llama-server /usr/local/bin/llama-server
RUN curl -L -o /model.gguf \
    https://huggingface.co/Qwen/Qwen2.5-Coder-1.5B-Instruct-GGUF/resolve/main/qwen2.5-coder-1.5b-instruct-q4_k_m.gguf
EXPOSE 8080
CMD ["llama-server", "-m", "/model.gguf", "--host", "0.0.0.0", "--port", "8080", "-c", "4096", "-t", "2", "--chat-template", "chatml"]
