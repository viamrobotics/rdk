# Simulated gripper 3D models

Each GLB is one link's visual mesh from the gripper's upstream ROS description, under the license
in its directory:

| Directory | Source | Commit | Meshes |
|---|---|---|---|
| `lite6_gripper` | [xArm-Developer/xarm_ros2](https://github.com/xArm-Developer/xarm_ros2) (BSD-3-Clause) | `34f6b7667a47d8b2b934411701e85e76b6dab239` | `xarm_description/meshes/gripper/lite/visual/{shell,finger1,finger2}.stl` |
| `robotiq_2f85` | [PickNikRobotics/ros2_robotiq_gripper](https://github.com/PickNikRobotics/ros2_robotiq_gripper) (BSD-3-Clause) | `a5e1405098166dd9bd63fd24b3c03173fc1cb984` | `robotiq_description/meshes/visual/2f_85/*.dae` |

Each file is named for the link it draws in `components/gripper/kinematics/<model>.json`, and was
converted as follows:

- Vertices are read in the URDF link frame, in meters. Every upstream visual origin is the identity.
- The center of the mesh's axis-aligned bounding box is subtracted, because the viewer draws a link's
  model at its geometry's center. The link's box geometry in the kinematics file has the same center
  and size; `models3d_test.go` checks that they agree.
- Vertices are welded. STL meshes carry no vertex normals, so theirs are smoothed across edges that
  meet at under 30°. DAE meshes keep their own normals.
- No materials are written, the same as the arm models.
