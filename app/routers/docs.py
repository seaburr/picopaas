"""In-app documentation, served to signed-in active users only (docs/*.md from the runtime image).

The Vue app used to bundle these files into a public JS chunk; now it fetches them here. The key is matched against a
fixed allow-list, so no request value ever reaches the filesystem.
"""
from pathlib import Path

from fastapi import APIRouter, Depends, HTTPException, Request
from fastapi.responses import JSONResponse

from app.db import get_db
from app.dependencies import _user_from_request

router = APIRouter(prefix="/docs-content", tags=["docs"], include_in_schema=False)

# Repo root in a checkout, /app in the image (the Dockerfile copies these to /app/docs/).
DOCS_DIR = Path(__file__).resolve().parent.parent.parent / "docs"
DOC_FILES = {
    "start": "START.md",
    "user": "USER_GUIDE.md",
    "api": "API.md",
    "cli": "CLI.md",
    "recipes": "RECIPES.md",
}


@router.get("/{key}")
def get_doc(key: str, request: Request, db=Depends(get_db)):
    user = _user_from_request(request, db)
    if user is None or user.status != "active":
        raise HTTPException(status_code=404, detail="Not Found")  # same as the Swagger pages: anonymous sees an unknown path
    name = DOC_FILES.get(key)
    if name is None:
        raise HTTPException(status_code=404, detail="Not Found")
    try:
        text = (DOCS_DIR / name).read_text(encoding="utf-8")
    except OSError:
        raise HTTPException(status_code=404, detail="This guide isn't available in this build.")
    return JSONResponse({"markdown": text}, headers={"Cache-Control": "no-store"})
