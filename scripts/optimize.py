"""Blender 4.2+ adapter invoked by the Go CLI; coordinates/output are mm.

Thin-wall checks sample inward face-normal rays, not a certified thickness proof.

Sub-threshold walls are remediated automatically: thickening pushes thin
vertices outward along their normals until both walls of the region reach
--thicken-target, then the mesh is voxel-remeshed again to heal the
self-intersections that displacement can create. Every remediation is recorded
in report['remediations'] so the fix is never silent.
"""
import argparse
import json
import math
from pathlib import Path
import sys

import bpy
import bmesh
from mathutils import Vector
from mathutils.bvhtree import BVHTree

# Readings at or below this are coincident-facet artifacts, not measurable walls.
DEGENERATE_MM = 0.01


def activate(obj):
    bpy.ops.object.select_all(action='DESELECT')
    obj.select_set(True)
    bpy.context.view_layer.objects.active = obj


def triangles(obj):
    obj.data.calc_loop_triangles()
    return len(obj.data.loop_triangles)


def topology(obj, repair=False):
    bm = bmesh.new()
    bm.from_mesh(obj.data)
    shells = 0
    if repair:
        bmesh.ops.remove_doubles(bm, verts=list(bm.verts), dist=0.00001)
        loose = [v for v in bm.verts if not v.link_faces]
        bmesh.ops.delete(bm, geom=loose, context='VERTS')
        boundary = [e for e in bm.edges if e.is_boundary]
        if boundary:
            bmesh.ops.holes_fill(bm, edges=boundary, sides=0)
        bmesh.ops.recalc_face_normals(bm, faces=list(bm.faces))
        # Correct inward orientation independently for every connected shell.
        remaining = set(bm.faces)
        while remaining:
            shells += 1
            shell, stack = [], [remaining.pop()]
            while stack:
                face = stack.pop()
                shell.append(face)
                for edge in face.edges:
                    for neighbor in edge.link_faces:
                        if neighbor in remaining:
                            remaining.remove(neighbor)
                            stack.append(neighbor)
            volume = 0.0
            for face in shell:
                origin = face.verts[0].co
                for i in range(1, len(face.verts)-1):
                    volume += origin.dot(face.verts[i].co.cross(face.verts[i+1].co))/6
            if volume < 0:
                bmesh.ops.reverse_faces(bm, faces=shell)
        bm.normal_update()
        bm.to_mesh(obj.data)
        obj.data.update()
    bad_edges = sum(not e.is_manifold or not e.is_contiguous for e in bm.edges)
    bad_vertices = sum(not v.is_manifold for v in bm.verts)
    result = {'watertight': bool(bm.faces) and bad_edges == 0 and bad_vertices == 0,
              'non_manifold_edges': bad_edges, 'non_manifold_vertices': bad_vertices,
              'connected_shells': shells if repair else None}
    bm.free()
    return result


def bounds(obj):
    points = [v.co for v in obj.data.vertices]
    if not points:
        raise RuntimeError('Input has no mesh vertices')
    return Vector(tuple(min(p[i] for p in points) for i in range(3))), Vector(tuple(max(p[i] for p in points) for i in range(3)))


def thin_walls(obj):
    bm = bmesh.new()
    bm.from_mesh(obj.data)
    bm.normal_update()
    bm.faces.ensure_lookup_table()
    tree = BVHTree.FromBMesh(bm)
    regions, missed, thin_count = {}, 0, 0
    epsilon = 0.0001
    for face in bm.faces:
        center, normal = face.calc_center_median(), face.normal
        if normal.length < 0.5:
            missed += 1
            continue
        hit, hit_normal, index, distance = tree.ray_cast(center-normal*epsilon, -normal)
        if hit is None or hit_normal.dot(normal) >= 0:
            missed += 1
            continue
        thickness = distance+epsilon
        if thickness < 0.8:
            thin_count += 1
            cell = tuple(math.floor(v/0.8) for v in center)
            if cell not in regions:
                regions[cell] = {'cell_min_mm': [i*0.8 for i in cell],
                                 'cell_max_mm': [(i+1)*0.8 for i in cell],
                                 'position_mm': list(center), 'minimum_thickness_mm': thickness,
                                 'sample_count': 0}
            region = regions[cell]
            region['sample_count'] += 1
            if thickness < region['minimum_thickness_mm']:
                region['minimum_thickness_mm'] = thickness
                region['position_mm'] = list(center)
    bm.free()
    return {'threshold_mm': 0.8, 'method': 'inward face-center normal ray samples',
            'limitation': 'Approximate surface samples; can miss oblique or unsampled fragile regions. Inspect in slicer.',
            'unresolved_samples': missed, 'thin_spot_count': thin_count, 'region_count': len(regions),
            'region_grid_mm': 0.8, 'regions': list(regions.values())}


def shells(bm):
    """Connected face groups, largest first."""
    remaining, groups = set(bm.faces), []
    while remaining:
        group, stack = [], [remaining.pop()]
        while stack:
            face = stack.pop()
            group.append(face)
            for edge in face.edges:
                for neighbor in edge.link_faces:
                    if neighbor in remaining:
                        remaining.remove(neighbor)
                        stack.append(neighbor)
        groups.append(group)
    groups.sort(key=len, reverse=True)
    return groups


def keep_largest_shell(obj):
    """Delete stray disconnected fragments. Returns a record or None.

    Voxel remeshing of a generated mesh routinely leaves small satellite shells
    (speckle around whiskers and fingers). They are unprintable debris and they
    also defeat the base-intersection check, which compares shell counts.
    """
    bm = bmesh.new()
    bm.from_mesh(obj.data)
    groups = shells(bm)
    if len(groups) < 2:
        bm.free()
        return None
    dropped = groups[1:]
    faces = sum(len(g) for g in dropped)
    verts = set()
    for group in dropped:
        for face in group:
            verts.update(face.verts)
    bmesh.ops.delete(bm, geom=list(verts), context='VERTS')
    bm.normal_update()
    bm.to_mesh(obj.data)
    obj.data.update()
    bm.free()
    return {'action': 'delete stray disconnected shells', 'shells_before': len(groups),
            'shells_removed': len(dropped), 'faces_removed': faces,
            'largest_shell_faces': len(groups[0])}


def measure_vertex_thickness(obj, threshold_mm):
    """Per-vertex wall thickness from an inward normal ray; inf where unmeasured.

    Uses the same opposing-normal test as thin_walls() but samples vertices
    rather than face centers, because vertices are what displacement moves.
    """
    bm = bmesh.new()
    bm.from_mesh(obj.data)
    bm.normal_update()
    bm.verts.ensure_lookup_table()
    tree = BVHTree.FromBMesh(bm)
    epsilon = 0.0001
    thickness, normals, neighbors = [], [], []
    for vertex in bm.verts:
        normal = vertex.normal.copy()
        normals.append(normal)
        neighbors.append([e.other_vert(vertex).index for e in vertex.link_edges])
        if normal.length < 0.5:
            thickness.append(float('inf'))
            continue
        hit, hit_normal, index, distance = tree.ray_cast(vertex.co-normal*epsilon, -normal)
        if hit is None or hit_normal.dot(normal) >= 0:
            thickness.append(float('inf'))
            continue
        thickness.append(distance+epsilon)
    bm.free()
    return thickness, normals, neighbors


def thicken_thin_walls(obj, target_mm, threshold_mm, smoothing_passes=12):
    """Displace sub-threshold walls outward to target_mm. Returns a record or None.

    A thin wall has solid on both sides of the ray, so each surface only has to
    move (target-thickness)/2 for the pair to reach the target. The scalar
    displacement field is Laplacian-smoothed so the fix blends into surrounding
    geometry instead of raising a ridge, while thin vertices are re-pinned to
    their required minimum after every pass so smoothing can never under-fix.
    """
    thickness, normals, neighbors = measure_vertex_thickness(obj, threshold_mm)
    # A measured thickness at or below the ray epsilon means the ray hit a
    # coincident or self-intersecting facet, not a wall with solid behind it.
    # Voxel remeshing of generated meshes leaves these routinely. Displacing
    # them is pointless -- it pushes by the full half-target and the reading
    # comes back unchanged -- so count them and leave them to the remesh.
    degenerate = [i for i, t in enumerate(thickness) if t <= DEGENERATE_MM]
    thin = [i for i, t in enumerate(thickness) if DEGENERATE_MM < t < threshold_mm]
    if not thin:
        return None
    required = [0.0]*len(thickness)
    for i in thin:
        required[i] = (target_mm-thickness[i])/2
    displacement = list(required)
    for _ in range(smoothing_passes):
        smoothed = list(displacement)
        for i, adjacent in enumerate(neighbors):
            if adjacent:
                smoothed[i] = 0.5*displacement[i]+0.5*sum(displacement[j] for j in adjacent)/len(adjacent)
        displacement = [max(smoothed[i], required[i]) for i in range(len(smoothed))]
    thinnest = min(thickness[i] for i in thin)
    for i, offset in enumerate(displacement):
        if offset > 0:
            obj.data.vertices[i].co = obj.data.vertices[i].co+normals[i]*offset
    obj.data.update()
    return {'action': 'thicken thin walls', 'threshold_mm': threshold_mm, 'target_mm': target_mm,
            'thin_vertex_count': len(thin), 'measured_minimum_thickness_mm': thinnest,
            'maximum_displacement_mm': max(displacement), 'smoothing_passes': smoothing_passes,
            'degenerate_sample_count': len(degenerate)}


def remesh_and_repair(obj, voxel_size, report, reason):
    """Voxel-remesh in place and re-verify; displacement can self-intersect."""
    obj.data.remesh_voxel_size = voxel_size
    obj.data.remesh_voxel_adaptivity = 0
    activate(obj)
    bpy.ops.object.voxel_remesh()
    state = topology(obj, repair=True)
    report['stages'].append('voxel remesh and repair after '+reason)
    if not state['watertight']:
        raise RuntimeError('Mesh is not watertight after '+reason+'; no STL exported')
    return state


def main(a, report):
    bpy.ops.object.select_all(action='SELECT')
    bpy.ops.object.delete(use_global=False)
    suffix = Path(a.input).suffix.lower()
    if suffix == '.glb':
        bpy.ops.import_scene.gltf(filepath=a.input)
    elif suffix == '.obj':
        bpy.ops.wm.obj_import(filepath=a.input, forward_axis='Y', up_axis='Z')
    else:
        bpy.ops.wm.stl_import(filepath=a.input, forward_axis='Y', up_axis='Z')
    objects = [o for o in bpy.context.scene.objects if o.type == 'MESH']
    if not objects:
        raise RuntimeError('Input contains no mesh objects')
    bpy.ops.object.select_all(action='DESELECT')
    for obj in objects:
        obj.select_set(True)
    bpy.context.view_layer.objects.active = objects[0]
    bpy.ops.object.convert(target='MESH')
    bpy.ops.object.join()
    obj = bpy.context.object
    # Bake all imported world transforms into vertices, then use numeric mm.
    obj.data.transform(obj.matrix_world)
    obj.matrix_world.identity()
    report['triangles_before'] = triangles(obj)
    lo, hi = bounds(obj)
    raw_height = hi.z-lo.z
    if raw_height <= 0:
        raise RuntimeError('Mesh must have positive Z height; orient upright first')
    # Voxel pitch is expressed in intended final mm without scaling before remesh.
    obj.data.remesh_voxel_size = a.voxel_size*raw_height/a.height
    obj.data.remesh_voxel_adaptivity = 0
    activate(obj)
    bpy.ops.object.voxel_remesh()
    report['stages'].append('voxel remesh')
    report['after_repair'] = topology(obj, repair=True)
    report['stages'].append('repair loose geometry, weld, fill boundaries, recalculate normals, verify')
    if not report['after_repair']['watertight']:
        raise RuntimeError('Mesh remains non-manifold after repair; no STL exported')
    record = keep_largest_shell(obj)
    if record is not None:
        report['remediations'].append(record)
        report['stages'].append('keep the largest shell, delete stray fragments')
        report['after_repair'] = topology(obj, repair=True)
        if not report['after_repair']['watertight']:
            raise RuntimeError('Mesh is not watertight after removing stray shells; no STL exported')
    lo, hi = bounds(obj)
    scale = a.height/(hi.z-lo.z)
    center = Vector(((lo.x+hi.x)/2, (lo.y+hi.y)/2, lo.z))
    for vertex in obj.data.vertices:
        vertex.co = (vertex.co-center)*scale
    report['stages'].append('scale character to target height')
    # Printability remediation happens here, in final mm and before the base is
    # fused, so displacement cannot disturb the flat bed contact.
    if not a.no_thicken:
        # Remeshing after each pass rebuilds vertices, so the next pass measures
        # a different mesh and can expose a region the previous one missed.
        # Iterate until no thin wall is left or the count stops falling, rather
        # than trusting a fixed pass count to converge.
        previous = None
        for attempt in range(a.thicken_passes):
            record = thicken_thin_walls(obj, a.thicken_target, a.thicken_threshold)
            if record is None:
                break
            record['pass'] = attempt+1
            report['remediations'].append(record)
            remesh_and_repair(obj, a.voxel_size, report,
                              'thickening pass %d' % (attempt+1))
            dropped = keep_largest_shell(obj)
            if dropped is not None:
                dropped['pass'] = attempt+1
                report['remediations'].append(dropped)
                remesh_and_repair(obj, a.voxel_size, report,
                                  'stray shell removal in pass %d' % (attempt+1))
            lo, hi = bounds(obj)
            rescale = a.height/(hi.z-lo.z)
            origin = Vector(((lo.x+hi.x)/2, (lo.y+hi.y)/2, lo.z))
            for vertex in obj.data.vertices:
                vertex.co = (vertex.co-origin)*rescale
            count = record['thin_vertex_count']
            if previous is not None and count >= previous*0.9:
                record['converged'] = 'thin count stopped falling; stopping passes'
                break
            previous = count
    if not a.no_base:
        # 2 mm base; embed character 0.2 mm for a volumetric union.
        for vertex in obj.data.vertices:
            vertex.co.z += 1.8
        bpy.ops.mesh.primitive_cylinder_add(vertices=128, radius=a.base_diameter/2, depth=2, location=(0, 0, 1))
        base = bpy.context.object
        activate(obj)
        union = obj.modifiers.new('Fuse round base', 'BOOLEAN')
        union.operation = 'UNION'
        union.solver = 'EXACT'
        union.object = base
        bpy.ops.object.modifier_apply(modifier=union.name)
        bpy.data.objects.remove(base, do_unlink=True)
        report['stages'].append('exact boolean union with 2 mm round base, 0.2 mm overlap')
    # The exact boolean emits slivers of its own where the input self-intersects,
    # so clear them before judging the union. A shell count alone cannot tell a
    # floating character from boolean debris; measure the result instead.
    record = keep_largest_shell(obj)
    if record is not None:
        record['stage'] = 'after base union'
        report['remediations'].append(record)
        report['stages'].append('delete boolean slivers left by the base union')
    report['final_topology'] = topology(obj, repair=True)
    # Blender's exact boolean can leave non-manifold edges where the character
    # grazes the base at a shallow angle; weld/fill does not always close them.
    # Remeshing heals it, exactly as it does after thickening displacement, so
    # do that rather than failing a mesh whose only defect is the union seam.
    if not report['final_topology']['watertight']:
        report['remediations'].append({
            'action': 'heal non-manifold base union by remeshing',
            'non_manifold_edges': report['final_topology']['non_manifold_edges'],
            'non_manifold_vertices': report['final_topology']['non_manifold_vertices'],
            'stage': 'after base union'})
        remesh_and_repair(obj, a.voxel_size, report, 'the base union')
        dropped = keep_largest_shell(obj)
        if dropped is not None:
            dropped['stage'] = 'after healing the base union'
            report['remediations'].append(dropped)
        report['final_topology'] = topology(obj, repair=True)
    if not a.no_base:
        lo, hi = bounds(obj)
        # The surviving body must still contain both parts: full character height
        # above the base, and the base's own footprint. Losing either to the
        # prune above means the two were never fused.
        if hi.z-lo.z < a.height:
            raise RuntimeError('Character is missing from the fused body; the base did not intersect it')
        if min(hi.x-lo.x, hi.y-lo.y) < a.base_diameter*0.98:
            raise RuntimeError('Base is missing from the fused body; the base did not intersect the character')
    report['watertight'] = report['final_topology']['watertight']
    if not report['watertight']:
        raise RuntimeError('Final mesh is not watertight; no STL exported')
    activate(obj)
    modifier = obj.modifiers.new('STL triangles', 'TRIANGULATE')
    bpy.ops.object.modifier_apply(modifier=modifier.name)
    report['thin_walls'] = thin_walls(obj)
    report['stages'].append('thin-wall report below 0.8 mm')
    report['triangles_after'] = triangles(obj)
    lo, hi = bounds(obj)
    report['final_dimensions_mm'] = list(hi-lo)
    bpy.ops.wm.stl_export(filepath=a.output, export_selected_objects=True,
                          apply_modifiers=True, forward_axis='Y', up_axis='Z')
    report['status'] = 'complete'


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    for flag in ['input', 'output', 'report']:
        parser.add_argument('--'+flag, required=True)
    parser.add_argument('--voxel-size', type=float, default=0.12)
    parser.add_argument('--height', type=float, default=32)
    parser.add_argument('--base-diameter', type=float, default=25)
    parser.add_argument('--no-base', action='store_true')
    parser.add_argument('--thicken-target', type=float, default=0.9,
                        help='wall thickness thin regions are raised to, in mm')
    parser.add_argument('--thicken-threshold', type=float, default=0.8,
                        help='walls thinner than this are remediated')
    parser.add_argument('--thicken-passes', type=int, default=4,
                        help='maximum remediation passes; stops early once converged')
    parser.add_argument('--no-thicken', action='store_true',
                        help='report thin walls without remediating them')
    args = parser.parse_args(sys.argv[sys.argv.index('--')+1:])
    report = {'status': 'failed', 'input': args.input, 'output': args.output,
              'settings': vars(args), 'stages': [], 'remediations': [], 'blender_version': bpy.app.version_string,
              'orientation': 'Z-up; source height normalized to target mm',
              'watertight_definition': 'closed consistently oriented edge/vertex manifold; not an intersection proof'}
    try:
        main(args, report)
    except Exception as error:
        report['error'] = str(error)
        raise
    finally:
        Path(args.report).write_text(json.dumps(report, indent=2)+'\n', encoding='utf-8')
