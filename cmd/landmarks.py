"""One local MediaPipe process per replay. stdin: JPEG paths, stdout: scores."""

import json
import sys

import mediapipe as mp


def clip(value):
    return min(1, max(0, value))


def face_data(points, blends, image):
    xs = [p.x for p in points]
    ys = [p.y for p in points]
    left, right = points[33], points[263]
    slope = (
        abs(left.y - right.y)
        * image.height
        / (abs(left.x - right.x) * image.width + 0.01)
    )
    pitch = (points[1].y - (left.y + right.y) / 2) / max(max(ys) - min(ys), 1e-6)
    return (
        min(xs),
        min(ys),
        max(xs),
        max(ys),
        points[1].x,
        points[1].y,
        {b.category_name: b.score for b in blends},
        slope,
        pitch,
    )


def score(faces, body):
    if not faces:
        return None
    # Prefer the larger left pane in calls. This is not identity recognition.
    x, y, u, v, nx, ny, b, roll, pitch = max(
        faces, key=lambda f: (f[2] - f[0]) * (1.5 if f[4] < 0.53 else 1)
    )
    width = u - x
    edge = min(x, y, 1 - u, 1 - v)
    framing = (
        clip((edge + 0.015) / 0.075)
        * clip((0.84 - width) / 0.24)
        * clip((width - 0.13) / 0.18)
    )

    def pair(key):
        return (b[key + "Left"] + b[key + "Right"]) / 2

    blink = pair("eyeBlink")
    smile = pair("mouthSmile")
    jaw = b["jawOpen"]
    if (
        (nx > 0.56 and width < 0.30)
        or framing < 0.38
        or blink > 0.66
        or roll > 0.64
        or not 0.075 <= pitch <= 0.31
    ):
        return None
    yaw = abs(nx - (x + u) / 2) / width
    # Reward visible shoulders only when the pose and face noses coincide.
    torso = 0
    if body:
        nose, left, right = body
        if (
            abs(nose[0] - nx) < 0.12
            and abs(nose[1] - ny) < 0.12
            and min(left[2], right[2]) > 0.65
            and 0 < left[0] < 1
            and 0 < right[0] < 1
        ):
            room = (1 - max(left[1], right[1])) / max(0.01, abs(left[0] - right[0]))
            torso = clip(room - 0.42) * clip((0.50 - width) / 0.18)
    bonus = (
        1.8
        + 1.55 * smile
        - 2.3 * clip((blink - 0.27) / 0.5)
        - 1.45 * clip((jaw - 0.14) / 0.32) * (1 - smile)
        + 0.9 * framing
        + 0.66 * torso
        - 0.85 * (yaw > 0.24)
        - 0.48 * (len(faces) > 1)
    )
    return {
        "bonus": bonus,
        "expression": [
            smile,
            jaw,
            pair("mouthPress"),
            b["mouthPucker"],
            b["browInnerUp"],
        ],
    }


def main():
    vision = mp.tasks.vision
    base = mp.tasks.BaseOptions
    face_opts = vision.FaceLandmarkerOptions(
        base_options=base(model_asset_path="land.task"),
        num_faces=4,
        output_face_blendshapes=True,
    )
    pose_opts = vision.PoseLandmarkerOptions(
        base_options=base(model_asset_path="pose.task")
    )
    scores = []
    with (
        vision.FaceLandmarker.create_from_options(face_opts) as face,
        vision.PoseLandmarker.create_from_options(pose_opts) as pose,
    ):
        for path in json.load(sys.stdin):
            image = mp.Image.create_from_file(path)
            result = face.detect(image)
            faces = [
                face_data(points, blends, image)
                for points, blends in zip(
                    result.face_landmarks, result.face_blendshapes
                )
            ]
            poses = pose.detect(image).pose_landmarks
            body = (
                [(p.x, p.y, p.visibility) for p in (poses[0][i] for i in (0, 11, 12))]
                if poses
                else []
            )
            scores.append(score(faces, body))
    json.dump(scores, sys.stdout, allow_nan=False)


if __name__ == "__main__":
    main()
