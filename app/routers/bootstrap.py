"""GET /bootstrap: what the app shell needs on first load in one round trip (me, projects, banner)."""
from typing import List

from fastapi import APIRouter, Depends, Request, Response
from pydantic import BaseModel
from sqlalchemy.orm import Session

from app import banner as banner_module
from app import models
from app.db import get_db
from app.dependencies import get_current_user
from app.routers import auth as auth_router
from app.routers import projects as projects_router
from app.schemas import MeOut

router = APIRouter(tags=["bootstrap"])


class BootstrapOut(BaseModel):
    me: MeOut
    projects: List[projects_router.ProjectOut]
    banner: banner_module.BannerOut


@router.get("/bootstrap", response_model=BootstrapOut)
def get_bootstrap(response: Response, request: Request, db: Session = Depends(get_db),
                  current_user: models.User = Depends(get_current_user)):
    """Same data and shapes as GET /auth/me, GET /projects and GET /api/banner. A pending or suspended account gets
    `projects: []` (GET /projects is 403 for it). Never cached: it is per user."""
    response.headers["Cache-Control"] = "no-store"
    return BootstrapOut(
        me=auth_router._me_out(current_user, db),
        projects=projects_router.project_list(db, current_user) if current_user.status == "active" else [],
        banner=banner_module.current(db),
    )
