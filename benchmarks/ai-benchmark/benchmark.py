import time
import json
import uuid
import argparse
import urllib.request
from datetime import datetime

def now():
    return time.time()

def send_request(url, model, prompt, stream, timeout):
    t0 = now()
    body = json.dumps({
        "model": model,
        "messages": [{"role": "user", "content": prompt}],
        "stream": stream,
        "stream_options": {"include_usage": True},
    }).encode()
    req = urllib.request.Request(
        url, data=body, headers={"Content-Type": "application/json"}
    )
    # urlopen raises HTTPError on a non-2xx status and does not read the body
    # up front, so lines arrive as the server sends them. The timeout applies
    # per read, so it bounds the gap between tokens rather than the whole run.
    r = urllib.request.urlopen(req, timeout=timeout)
    if not stream:
        raise RuntimeError("Use stream=True for token timestamps")

    token_times = []
    usage = None

    for raw in r:
        line = raw.strip()
        if not line:
            continue
        if not line.startswith(b"data: "):
            continue

        payload = line[len(b"data: "):].strip()
        if payload == b"[DONE]":
            break

        try:
            chunk = json.loads(payload)
        except (json.JSONDecodeError, UnicodeDecodeError):
            continue
        if not isinstance(chunk, dict):
            continue
        if chunk.get("usage") is not None:
            usage = chunk["usage"]

        # vLLM sends an empty assistant role before the first generated text.
        # Finish and usage chunks can also arrive without any output.
        choices = chunk.get("choices")
        if not isinstance(choices, list) or not choices or not isinstance(choices[0], dict):
            continue
        delta = choices[0].get("delta")
        if isinstance(delta, dict) and any(
            delta.get(field) for field in ("content", "reasoning", "reasoning_content")
        ):
            token_times.append(now())

    t_end = now()
    return {
        "t0": t0,
        "t_first": token_times[0] if token_times else None,
        "t_tokens": token_times,
        "t_end": t_end,
        "usage": usage,
    }


def main():
    parser = argparse.ArgumentParser(description="vLLM benchmark client")
    parser.add_argument("--vllm-url", default="http://127.0.0.1:8000/v1/chat/completions",
                        help="vLLM OpenAI-compatible endpoint")
    parser.add_argument("--model", default="Qwen/Qwen3-8B",
                        help="Model name registered on the vLLM server")
    parser.add_argument("--prompt", default="Explain the difference between supervised and unsupervised learning.",
                        help="Prompt text for each request")
    parser.add_argument("--warmup", type=int, default=30,
                        help="Number of warmup requests (default: 30)")
    parser.add_argument("--runs", type=int, default=200,
                        help="Number of benchmark requests (default: 200)")
    parser.add_argument("--timeout", type=float, default=60.0,
                        help="Seconds to wait for the next chunk before giving up (default: 60)")
    parser.add_argument("--output", default=None,
                        help="Output file path (default: auto-generated)")
    args = parser.parse_args()

    fname = args.output or f"bench_{uuid.uuid4().hex}.jsonl"

    print(f"vLLM URL:    {args.vllm_url}")
    print(f"Model:       {args.model}")
    print(f"Warmup:      {args.warmup}")
    print(f"Runs:        {args.runs}")
    print(f"Output:      {fname}")
    print()

    print("warmup...")
    for i in range(args.warmup):
        send_request(args.vllm_url, args.model, args.prompt, stream=True, timeout=args.timeout)
        if (i + 1) % 10 == 0:
            print(f"  {i + 1}/{args.warmup}")

    print("running...")
    with open(fname, "w") as f:
        for i in range(args.runs):
            data = send_request(args.vllm_url, args.model, args.prompt, stream=True, timeout=args.timeout)
            f.write(json.dumps(data) + "\n")
            if (i + 1) % 10 == 0:
                print(f"  {i + 1}/{args.runs}")

    print("saved:", fname)


if __name__ == "__main__":
    main()
